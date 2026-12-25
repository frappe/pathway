// Package admission answers who is calling and whether they may call this model. It is the first
// hop of every request: bearer → key → group, then the pure decision over the two.
package admission

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/frappe/pathway/internal/domain"
	"github.com/frappe/pathway/internal/repository"
)

// Identity is everything the rest of the request path needs to know about the caller. Carried in
// the request context from the auth middleware onward, so no later stage re-reads the store.
type Identity struct {
	MeterID string // sha256(secret) — the key's record id, and the usage bucket's owner
	Key     domain.KeyRecord
	Grant   domain.GroupRecord // every group the key is in, unioned into one grant
}

// Prefix is the API Key doc name: what usage accrues against and what appears in logs.
func (i Identity) Prefix() string { return i.Key.KeyPrefix }

type Service struct {
	keys   repository.Keys
	groups repository.Groups
	limits repository.Limits
	// Now is the clock the limit windows are read off. A field so a test can move it.
	Now func() time.Time

	// sessions is what is open through this gateway, requests being answered and realtime
	// sessions alike, by Holder.Counter.
	// ponytail: counted in this process, so a geography running two gateways allows the cap on
	// each. Count in the store, under a lease a dead gateway cannot hold, once one runs two.
	// ponytail: one lock for every request; shard it by holder if it shows in a profile.
	sessionsMu sync.Mutex
	sessions   map[string]int64
}

func New(keys repository.Keys, groups repository.Groups, limits repository.Limits) *Service {
	return &Service{keys: keys, groups: groups, limits: limits, Now: time.Now, sessions: map[string]int64{}}
}

// OpenSession counts a request or realtime session the key opens on model, and hands back what
// counts it closed. It is counted where requests are: under the team on that model, and under the
// key. One already holding its concurrent_sessions open is refused with a 429: nothing says when
// one will end, so it names no Retry-After.
func (s *Service) OpenSession(id Identity, model string) (closed func(), err error) {
	holders := domain.SessionHolders(id.Key, model)
	s.sessionsMu.Lock()
	defer s.sessionsMu.Unlock()
	for _, holder := range holders {
		for _, limit := range holder.Limits {
			if s.sessions[holder.Counter()] >= limit.Value {
				on := ""
				if holder.Model != "" {
					on = " on " + holder.Model
				}
				return nil, domain.Deny(429, fmt.Sprintf("concurrent session limit reached: %d open at once%s", limit.Value, on))
			}
		}
	}
	for _, holder := range holders {
		s.sessions[holder.Counter()]++
	}
	return func() {
		s.sessionsMu.Lock()
		defer s.sessionsMu.Unlock()
		for _, holder := range holders {
			if s.sessions[holder.Counter()]--; s.sessions[holder.Counter()] <= 0 {
				delete(s.sessions, holder.Counter())
			}
		}
	}, nil
}

// Admit counts this request against the limits that hold for the key on model — its team's on
// that model and the key's own, every model together — and refuses with a 429 naming the limit
// already spent. A key under no limit costs no store call.
func (s *Service) Admit(ctx context.Context, id Identity, model string) error {
	return s.admit(ctx, domain.Holders(id.Key, model))
}

// AdmitFallback counts a fallback to model against the team's limits on it. The key's own were
// counted when the request was admitted.
func (s *Service) AdmitFallback(ctx context.Context, id Identity, model string) error {
	return s.admit(ctx, domain.FallbackHolders(id.Key, model))
}

func (s *Service) admit(ctx context.Context, holders []domain.Holder) error {
	if len(holders) == 0 {
		return nil
	}
	now := s.Now()
	exceeded, err := s.limits.Admit(ctx, holders, now)
	if err != nil {
		return domain.StoreError("limit store error", err)
	}
	if len(exceeded) > 0 {
		return domain.LimitDenial(exceeded, now)
	}
	return nil
}

// Identify resolves an Authorization header to its key. One read: the key, its team's record and
// the groups it is in come back together. The team's verdicts are applied onto the key here, so
// every later stage reads one record; a key with no team record is read as pushed, its team's
// fields still on it.
func (s *Service) Identify(ctx context.Context, authorization string) (Identity, error) {
	secret := domain.Bearer(authorization)
	if secret == "" {
		return Identity{}, domain.Deny(401, "missing api key")
	}
	meterID := domain.SHA256Hex(secret)

	holder, found, err := s.keys.Resolve(ctx, meterID)
	if err != nil {
		return Identity{}, domain.StoreError("key store error", err)
	}
	if !found {
		return Identity{}, domain.Deny(401, "unknown api key")
	}

	grant, err := s.grant(ctx, holder.Key.Groups, holder.Groups)
	if err != nil {
		return Identity{}, domain.StoreError("group store error", err)
	}
	key := holder.Key
	if holder.Team != nil {
		key = key.Under(*holder.Team)
	}
	return Identity{MeterID: meterID, Key: key, Grant: grant}, nil
}

// grant is the union of what every group the key is in grants. Always a fresh map: the store hands
// back its own set by reference, and unioning into that would edit the group itself.
//
// The names are the key's; read is what the store fetched beside it. A name it did not fetch is
// read on its own, so a store that splits a group list differently costs a round trip, not a grant.
func (s *Service) grant(ctx context.Context, names map[string]bool, read map[string]domain.GroupRecord) (domain.GroupRecord, error) {
	if len(names) == 0 {
		return domain.GroupRecord{}, nil
	}
	models := map[string]bool{}
	for name := range names {
		grp, ok := read[name]
		if !ok {
			var err error
			if grp, err = s.groups.Get(ctx, name); err != nil {
				return domain.GroupRecord{}, err
			}
		}
		for model := range grp.Models {
			models[model] = true
		}
	}
	return domain.GroupRecord{Models: models}, nil
}

// Authorize is the admission decision itself: pure, and the same one /v1/models filters its list
// with, so the catalogue can never disagree with what the inference path admits.
func (s *Service) Authorize(id Identity, model string) error {
	if status, reason := domain.Evaluate(id.Key, id.Grant, model); status != 200 {
		return domain.Deny(status, reason)
	}
	return nil
}
