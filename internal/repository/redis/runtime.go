package redis

import (
	"context"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/frappe/pathway/internal/domain"
	"github.com/frappe/pathway/internal/repository"
)

// Gateway-local runtime state: who is pinned where, what is running right now, and which targets
// have stopped answering. None of it is pushed — the control plane has no view of any of it.

const (
	// inflightWindow bounds how long an admitted request counts against its engine — longer than
	// any real generation, short enough that a lost release clears on its own.
	inflightWindow = 15 * time.Minute
	// healthTTL is how long a target stays retired in silence — really "how long before traffic
	// tries again". Short, because the only way back in is a success, and nothing is sent while out.
	healthTTL = 60 * time.Second
)

type sessions struct{ rdb *redis.Client }

func (s sessions) Pin(ctx context.Context, session, engineURL string, ttl time.Duration) error {
	return s.rdb.Set(ctx, "sticky:"+session, engineURL, ttl).Err()
}

type inFlight struct{ rdb *redis.Client }

func inflightKey(engineURL string) string { return "inflight:" + engineURL }

// queueCounts queues, per engine, a trim of entries older than the window and a count of the rest.
// A sorted set scored by admit time rather than a counter: metering is best effort, and a counter
// that missed one release would hold that request forever. Here the entry ages out.
func queueCounts(ctx context.Context, p redis.Pipeliner, engineURLs []string) []*redis.IntCmd {
	cutoff := strconv.FormatInt(time.Now().Add(-inflightWindow).Unix(), 10)
	cards := make([]*redis.IntCmd, len(engineURLs))
	for i, engineURL := range engineURLs {
		key := inflightKey(engineURL)
		p.ZRemRangeByScore(ctx, key, "-inf", "("+cutoff)
		cards[i] = p.ZCard(ctx, key)
	}
	return cards
}

func cardCounts(cards []*redis.IntCmd) []int {
	counts := make([]int, len(cards))
	for i, card := range cards {
		counts[i] = int(card.Val())
	}
	return counts
}

func (f inFlight) Counts(ctx context.Context, engineURLs []string) ([]int, error) {
	var cards []*redis.IntCmd
	_, err := f.rdb.Pipelined(ctx, func(p redis.Pipeliner) error {
		cards = queueCounts(ctx, p, engineURLs)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return cardCounts(cards), nil
}

// PickState is one round trip: the counts, and one MGET over the session's pin and every engine's
// failure count. A missing or unparseable count is 0, which reads as healthy. The pin's key goes
// last, so each count sits at its engine's index.
func (f inFlight) PickState(ctx context.Context, session string, engineURLs []string) (repository.PickState, error) {
	redisKeys := make([]string, len(engineURLs), len(engineURLs)+1)
	for i, engineURL := range engineURLs {
		redisKeys[i] = healthKey(engineURL)
	}
	if session != "" {
		redisKeys = append(redisKeys, "sticky:"+session)
	}
	if len(redisKeys) == 0 {
		return repository.PickState{}, nil
	}
	var cards []*redis.IntCmd
	var read *redis.SliceCmd
	_, err := f.rdb.Pipelined(ctx, func(p redis.Pipeliner) error {
		cards = queueCounts(ctx, p, engineURLs)
		read = p.MGet(ctx, redisKeys...)
		return nil
	})
	if err != nil {
		return repository.PickState{}, err
	}
	values := read.Val()
	state := repository.PickState{InFlight: cardCounts(cards), Failures: make([]int, len(engineURLs))}
	for i := range engineURLs {
		text, _ := values[i].(string)
		state.Failures[i], _ = strconv.Atoi(text)
	}
	if session != "" {
		state.Sticky, _ = values[len(engineURLs)].(string)
	}
	return state, nil
}

func (f inFlight) Claim(ctx context.Context, engineURL, requestID string) error {
	key := inflightKey(engineURL)
	// One round trip, not two: this sits on the request's critical path, unlike the release.
	// Transactional so the claim and its expiry cannot land apart — a set that kept its members
	// but lost its TTL would linger after the engine was retired.
	_, err := f.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.ZAdd(ctx, key, redis.Z{Score: float64(time.Now().Unix()), Member: requestID})
		p.Expire(ctx, key, 2*inflightWindow) // a retired engine's set disappears on its own
		return nil
	})
	return err
}

// Release crosses a finished request off its engine. Silent for a request that claimed nothing — a
// denial never reaches the metering path at all.
func (f inFlight) Release(ctx context.Context, engineURL, requestID string) error {
	if engineURL == "" || requestID == "" {
		return nil
	}
	return f.rdb.ZRem(ctx, inflightKey(engineURL), requestID).Err()
}

type health struct{ rdb *redis.Client }

func healthKey(target string) string { return "health:" + target }

func (h health) RecordFailure(ctx context.Context, target string) error {
	key := healthKey(target)
	// Transactional, and this is the one that matters: the TTL is the ONLY way back. An ejected
	// target gets no traffic, so no success clears the counter and no failure re-sets the expiry —
	// an INCR that landed without its EXPIRE would eject a healthy engine permanently.
	_, err := h.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.Incr(ctx, key)
		p.Expire(ctx, key, healthTTL)
		return nil
	})
	return err
}

// RecordSuccess clears the count outright, so a target has to fail EjectAfter times in a row — not
// EjectAfter times ever — before it is dropped.
func (h health) RecordSuccess(ctx context.Context, target string) error {
	return h.rdb.Del(ctx, healthKey(target)).Err()
}

type providerKeys struct{ rdb *redis.Client }

func providerKeyKey(id string) string { return "pk:" + id }

// countScript is one script so a counter never lands without its class, and an attempt never
// shows as a request that answered nothing. Once per attempt (onceScript): the marker only has to
// outlive the client's resends, which are over within seconds. No expiry on the hash: Take is what
// clears it.
//
// KEYS[1] counted:<attempt>, KEYS[2] pk:<key id>; ARGV[1] the status class, ARGV[2] '1' when the
// key was rejected, ARGV[3] now, ARGV[4] '1' when it was rate limited.
var countScript = onceScript(time.Minute, `
local key = KEYS[2]
redis.call('HINCRBY', key, 'requests', 1)
redis.call('HINCRBY', key, ARGV[1], 1)
if ARGV[2] == '1' then
  redis.call('HINCRBY', key, 'rejected', 1)
end
redis.call('HSET', key, 'last_used', ARGV[3])
if ARGV[4] == '1' then
  redis.call('HSET', key, 'last_rate_limited', ARGV[3])
end
return 1`)

// Count names the attempt before it sends, so a resend of the same call carries the same marker.
func (p providerKeys) Count(ctx context.Context, id string, status int) error {
	return p.count(ctx, "counted:"+domain.NewRequestID(), id, status)
}

func (p providerKeys) count(ctx context.Context, marker, id string, status int) error {
	_, err := landOnce(ctx, p.rdb, countScript, marker, []string{providerKeyKey(id)},
		domain.KeyStatusClass(status), flag(domain.IsKeyRejected(status)), time.Now().Unix(), flag(status == 429))
	return err
}

// Take reads and deletes every hash in one transaction, so a Count lands either before the read
// or after the delete — never between.
func (p providerKeys) Take(ctx context.Context, ids []string) (map[string]domain.KeyStats, error) {
	reads := make([]*redis.MapStringStringCmd, len(ids))
	_, err := p.rdb.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
		for i, id := range ids {
			reads[i] = pipe.HGetAll(ctx, providerKeyKey(id))
			pipe.Del(ctx, providerKeyKey(id))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	stats := make(map[string]domain.KeyStats, len(ids))
	for i, id := range ids {
		fields := reads[i].Val()
		stats[id] = domain.KeyStats{
			Requests: counter(fields["requests"]), OK: counter(fields["ok"]),
			RateLimited: counter(fields["rate_limited"]), Rejected: counter(fields["rejected"]),
			Unauthorized: counter(fields["unauthorized"]), Unpaid: counter(fields["unpaid"]),
			Forbidden: counter(fields["forbidden"]),
			Failed:    counter(fields["failed"]), LastUsed: counter(fields["last_used"]),
			LastRateLimited: counter(fields["last_rate_limited"]),
		}
	}
	return stats, nil
}

// counter reads a hash field as a number; absent or unreadable is 0.
func counter(text string) int64 {
	value, _ := strconv.ParseInt(text, 10, 64)
	return value
}
