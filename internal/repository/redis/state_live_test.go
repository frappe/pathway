//go:build live

// Run against a throwaway server: `redis-server --port 6390 &` then
// `go test -tags live ./internal/repository/redis/ -run TestState -redis localhost:6390`.
// Tagged out of the default build so CI needs no Redis.
package redis

import (
	"context"
	goflag "flag"
	"fmt"
	"testing"
	"time"

	"github.com/frappe/pathway/internal/domain"
	"github.com/frappe/pathway/internal/repository"
)

// sibling finds a distinct id in the same bucket as `id` — a bucket push only ever carries and
// prunes its own members, so the fixtures must respect the labeling the control plane uses.
func sibling(t *testing.T, id string) string {
	t.Helper()
	for i := 0; i < 4096; i++ {
		candidate := fmt.Sprintf("%s-sib%d", id, i)
		if domain.BucketOf(candidate) == domain.BucketOf(id) {
			return candidate
		}
	}
	t.Fatal("no sibling found")
	return ""
}

var redisAddr = goflag.String("redis", "localhost:6390", "address of a THROWAWAY redis — the test flushes it")

func liveStore(t *testing.T) (*Client, repository.State) {
	t.Helper()
	client := New(*redisAddr, "", func() time.Duration { return time.Hour })
	ctx := context.Background()
	if err := client.Ping(ctx); err != nil {
		t.Skipf("no redis at %s: %v", *redisAddr, err)
	}
	if err := client.rdb.FlushDB(ctx).Err(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	t.Cleanup(func() { client.Close() })
	return client, client.Store().State
}

func TestStateApplyAgainstRealRedis(t *testing.T) {
	client, state := liveStore(t)
	ctx := context.Background()

	// Seed records the push will and will not name, plus one in an untouched bucket.
	client.rdb.HSet(ctx, "model_group:stale", "models", "m")
	client.rdb.HSet(ctx, "key:aa", "status", "active")
	client.rdb.HSet(ctx, "key:bb", "status", "active")
	client.rdb.Set(ctx, "deploy:stale", "[]", 0)
	client.rdb.Set(ctx, "usage:prefix", "untouchable", 0)

	pushed := domain.BucketOf("aa")
	if pushed == domain.BucketOf("bb") {
		t.Fatal("fixture ids landed in one bucket")
	}
	kept := sibling(t, "aa") // named in aa's bucket, so the push keeps it while pruning aa
	counts, err := state.Apply(ctx, repository.StatePush{
		Groups: &repository.GroupsPush{
			Hash:    "gh",
			Records: []repository.GroupUpsert{{Name: "acme", Models: "m1"}},
		},
		Keys: map[string]repository.KeyBucket{
			pushed: {Hash: "kh", Records: []repository.KeyUpsert{
				{MeterID: kept, Prefix: "K-kept", Team: "T-1", Status: "active", Geography: "eu"},
			}},
		},
		Routes: &repository.RoutesPush{
			Hash: "rh",
			Table: map[string][]domain.Route{
				"m1": {{EngineURL: "https://box/e/md1", Healthy: true}},
			},
		},
	})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if counts.Groups != 1 || counts.Keys != 1 || counts.Routes != 1 {
		t.Errorf("counts = %+v", counts)
	}
	if rec, _, err := client.Store().Keys.Resolve(ctx, kept); err != nil || rec.Key.Geography != "eu" || rec.Key.Team != "T-1" {
		t.Errorf("pushed key = %+v, %v; want its team and pin", rec, err)
	}

	for key, want := range map[string]bool{
		"model_group:acme":  true,
		"model_group:stale": false, // unnamed → pruned
		"key:" + kept:       true,
		"key:aa":            false, // in the pushed bucket, unnamed → pruned
		"key:bb":            true,  // its bucket was not pushed → survives
		"deploy:m1":         true,
		"deploy:stale":      false,
		"usage:prefix":      true, // never a prune target
	} {
		n, err := client.rdb.Exists(ctx, key).Result()
		if err != nil {
			t.Fatalf("EXISTS %s: %v", key, err)
		}
		if (n == 1) != want {
			t.Errorf("%s exists = %v, want %v", key, n == 1, want)
		}
	}

	hashes, err := state.Hashes(ctx)
	if err != nil {
		t.Fatalf("Hashes: %v", err)
	}
	want := map[string]string{"groups": "gh", "routes": "rh", "keys:" + pushed: "kh"}
	for field, hash := range want {
		if hashes[field] != hash {
			t.Errorf("hashes[%s] = %q, want %q", field, hashes[field], hash)
		}
	}

	// An empty bucket prunes its members and drops its hash — the delete path of the gate.
	if _, err := state.Apply(ctx, repository.StatePush{
		Keys: map[string]repository.KeyBucket{pushed: {}},
	}); err != nil {
		t.Fatalf("Apply empty bucket: %v", err)
	}
	if n, _ := client.rdb.Exists(ctx, "key:"+kept).Result(); n != 0 {
		t.Error("emptied bucket kept its member")
	}
	if hashes, _ = state.Hashes(ctx); hashes["keys:"+pushed] != "" {
		t.Errorf("emptied bucket kept its hash %q", hashes["keys:"+pushed])
	}
}

// A push lands the whole policy on the key and strips what older control planes wrote there.
func TestAKeyRecordRoundTripsItsPolicy(t *testing.T) {
	client, state := liveStore(t)
	ctx := context.Background()
	client.rdb.HSet(ctx, "key:aa", "user", "GU-1", "can_read_balance", "1", spentFieldFor(domain.WindowMonth, time.Now()), "40")
	bucket := domain.BucketOf("aa")
	if _, err := state.Apply(ctx, repository.StatePush{Keys: map[string]repository.KeyBucket{
		bucket: {Hash: "kh", Records: []repository.KeyUpsert{{
			MeterID: "aa", Prefix: "abc", Team: "T-1", Status: "active", Groups: "acme", Allow: "m9",
			Deny: "m2", Limited: true, LogPayloads: true, Geography: "eu", Budget: 1_000,
			Limits: "requests:1m:5",
		}}},
	}}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	holder, found, err := client.Store().Keys.Resolve(ctx, "aa")
	rec := holder.Key
	if err != nil || !found || rec.Team != "T-1" || !rec.Groups["acme"] || !rec.Allow["m9"] || !rec.Deny["m2"] ||
		!rec.Limited || !rec.LogPayloads || rec.Geography != "eu" || rec.Budget != 1_000 ||
		rec.Spent != 40 || len(rec.Limits) != 1 {
		t.Errorf("Resolve = %+v, %v, %v; want every pushed field and spent left alone", rec, found, err)
	}
	for _, stale := range []string{"user", "can_read_balance"} {
		if client.rdb.HExists(ctx, "key:aa", stale).Val() {
			t.Errorf("stale field %q survived the push", stale)
		}
	}
}

// The push is hash-gated: a pushed record that expired would stay missing until its section
// changed. So nothing the control plane pushes may carry a TTL, including after the two gateway
// writes that touch a pushed record — an accrual and a spend adjustment on the key.
func TestPushedStateNeverExpires(t *testing.T) {
	client, state := liveStore(t)
	ctx := context.Background()
	push := repository.StatePush{
		Groups: &repository.GroupsPush{Hash: "gh", Records: []repository.GroupUpsert{{Name: "acme", Models: "m"}}},
		Keys: map[string]repository.KeyBucket{domain.BucketOf("aa"): {
			Hash: "kh", Records: []repository.KeyUpsert{{
				MeterID: "aa", Prefix: "abc", Team: "T-1", Status: "active", Budget: 1_000, Limits: "requests:1m:5",
			}},
		}},
		Routes: &repository.RoutesPush{Hash: "rh", Table: map[string][]domain.Route{"m": {{EngineURL: "http://e", Healthy: true}}}},
	}
	if _, err := state.Apply(ctx, push); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if err := client.Store().Usage.Accrue(ctx, liveAccrual("abc", "aa", 250)); err != nil {
		t.Fatalf("Accrue: %v", err)
	}
	if _, _, _, err := client.Store().Keys.AdjustSpent(ctx, "aa", "adj-1", -50); err != nil {
		t.Fatalf("AdjustSpent: %v", err)
	}
	for _, key := range []string{"model_group:acme", "key:aa", "deploy:m", stateHashKey} {
		// -1 is "exists, no expiry"; -2 would be a record the push never wrote.
		if ttl := client.rdb.TTL(ctx, key).Val(); ttl != -1 {
			t.Errorf("%s: ttl = %d, want -1 (no expiry)", key, ttl)
		}
	}
}

// The client sends a count again when it lost the reply. The same attempt lands once, under the
// marker its first send set; another attempt on the same key lands beside it.
func TestAnAttemptCountedTwiceLandsOnce(t *testing.T) {
	client, _ := liveStore(t)
	ctx, keys := context.Background(), providerKeys{client.rdb}
	for range 2 {
		if err := keys.count(ctx, "counted:a1", "k1", 429); err != nil {
			t.Fatalf("count: %v", err)
		}
	}
	if err := keys.count(ctx, "counted:a2", "k1", 200); err != nil {
		t.Fatalf("count: %v", err)
	}
	stats, err := keys.Take(ctx, []string{"k1"})
	if err != nil {
		t.Fatalf("take: %v", err)
	}
	if got := stats["k1"]; got.Requests != 2 || got.RateLimited != 1 || got.OK != 1 {
		t.Errorf("stats = %+v, want 2 requests: one rate limited, one ok", got)
	}
	if ttl := client.rdb.TTL(ctx, "counted:a1").Val(); ttl <= 0 || ttl > time.Minute {
		t.Errorf("counted:a1 ttl = %v, want within a minute", ttl)
	}
}

// Take answers what was counted and leaves nothing behind: the next read is zeros.
func TestProviderKeysTakeClears(t *testing.T) {
	client, _ := liveStore(t)
	ctx, keys := context.Background(), client.Store().ProviderKeys
	for _, status := range []int{200, 429, 401} {
		if err := keys.Count(ctx, "k1", status); err != nil {
			t.Fatalf("count: %v", err)
		}
	}
	stats, err := keys.Take(ctx, []string{"k1", "k2"})
	if err != nil {
		t.Fatalf("take: %v", err)
	}
	if got := stats["k1"]; got.Requests != 3 || got.OK != 1 || got.RateLimited != 1 || got.Rejected != 1 || got.LastUsed == 0 {
		t.Errorf("first take = %+v", got)
	}
	if stats["k2"] != (domain.KeyStats{}) {
		t.Errorf("never dialled = %+v, want zeros", stats["k2"])
	}
	if n := client.rdb.Exists(ctx, providerKeyKey("k1")).Val(); n != 0 {
		t.Errorf("pk:k1 still exists after take")
	}
	if again, _ := keys.Take(ctx, []string{"k1"}); again["k1"] != (domain.KeyStats{}) {
		t.Errorf("second take = %+v, want zeros", again["k1"])
	}
}

// A team record lands in its bucket and comes back with the key that names it, in the one call;
// a key naming a team the store does not hold comes back without one.
func TestATeamRecordResolvesWithItsKey(t *testing.T) {
	client, state := liveStore(t)
	ctx := context.Background()
	bucket := domain.BucketOf("T-1")
	key := sibling(t, "aa")

	counts, err := state.Apply(ctx, repository.StatePush{
		Teams: map[string]repository.TeamBucket{bucket: {Hash: "th", Records: []repository.TeamUpsert{
			{Team: "T-1", Limited: true, Limits: "requests:1m:5"},
		}}},
		Keys: map[string]repository.KeyBucket{domain.BucketOf(key): {Hash: "kh", Records: []repository.KeyUpsert{
			{MeterID: key, Prefix: "K-1", Team: "T-1", Status: "active"},
			{MeterID: "aa", Prefix: "K-2", Team: "T-none", Status: "active"},
		}}},
	})
	if err != nil || counts.Teams != 1 || counts.Keys != 2 {
		t.Fatalf("Apply: %v, counts %+v", err, counts)
	}
	holder, found, err := client.Store().Keys.Resolve(ctx, key)
	if err != nil || !found || holder.Team == nil {
		t.Fatalf("resolve = %+v, %v, %v; want the team record", holder, found, err)
	}
	if !holder.Team.Limited || len(holder.Team.Limits) != 1 || holder.Team.Limits[0].Value != 5 {
		t.Errorf("team = %+v", *holder.Team)
	}
	if holder, _, _ := client.Store().Keys.Resolve(ctx, "aa"); holder.Team != nil {
		t.Errorf("a key naming an unpushed team carries %+v", holder.Team)
	}
	if hashes, _ := state.Hashes(ctx); hashes["teams:"+bucket] != "th" {
		t.Errorf("hashes = %v", hashes)
	}
}
