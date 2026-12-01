package routing

import (
	"context"
	"time"

	"github.com/frappe/pathway/internal/domain"
)

// pickEngine is the self-hosted router: a table of engines and ingresses of ours, each with
// capacity, an in-flight count and a failure count. A session is pinned to the row it lands on so
// its prefix cache stays warm, and the row's slot is claimed until Release.
func (s *Service) pickEngine(ctx context.Context, req Request, table []domain.Route, session string, ttl time.Duration) (Decision, error) {
	stickyURL, failures := s.loadState(ctx, table, session, req.RequestID)
	for i := range failures {
		if failures[i] >= domain.EjectAfter {
			table[i].Healthy = false
			s.log.Debug("target ejected", "engine", table[i].EngineURL, "failures", failures[i])
		}
	}

	route, status := domain.PickRoute(table, stickyURL, s.region)
	if status == 429 {
		route, status = s.waitForRoom(ctx, table, stickyURL, req.RequestID)
	}
	if status == 429 {
		return Decision{}, domain.Deny(429, "every replica of "+req.Model+" is at capacity")
	}
	if status != 200 {
		return Decision{}, domain.Deny(503, "no healthy server for model")
	}

	if session != "" {
		if err := s.sessions.Pin(ctx, session, route.EngineURL, ttl); err != nil {
			// A lost pin costs one cold prefix cache, not a wrong answer.
			s.log.Warn("session pin failed", "rid", req.RequestID, "session", session, "err", err)
		}
	}

	decision := Decision{
		Route:     route,
		RequestID: req.RequestID,
		// An engine has the one credential, its internal key.
		Key:     s.PickKey(route.Keyring()),
		Session: session,
	}
	if route.IsIngress() && session != "" {
		decision.SessionKey = domain.SHA256Hex(session)
	}
	if err := s.inFlight.Claim(ctx, route.EngineURL, decision.RequestID); err != nil {
		// Undercounting an engine biases it toward more traffic; refusing the request over a
		// counter would be worse.
		s.log.Warn("in-flight claim failed", "rid", decision.RequestID, "engine", route.EngineURL, "err", err)
	}
	s.log.Debug("route picked",
		"model", req.Model, "engine", route.EngineURL, "deployment", route.Deployment,
		"kind", route.Kind, "in_flight", route.InFlight, "sticky", stickyURL != "",
		"candidates", len(table), "rid", decision.RequestID)
	return decision, nil
}

// capacityPoll is how often a waiting pick re-reads the in-flight counts.
const capacityPoll = 50 * time.Millisecond

// waitForRoom re-picks until a replica has room, the wait runs out, or the client leaves. Nothing is
// claimed while waiting, and this sits above meter, so a request that gives up bills nothing.
// ponytail: polls the in-flight store every capacityPoll per waiting request; a release
// notification is the upgrade if many requests wait at once.
func (s *Service) waitForRoom(ctx context.Context, table []domain.Route, stickyURL, requestID string) (domain.Route, int) {
	var wait time.Duration
	if s.capacityWait != nil {
		wait = s.capacityWait()
	}
	deadline := time.Now().Add(wait)
	for time.Until(deadline) > 0 {
		timer := time.NewTimer(min(capacityPoll, time.Until(deadline)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return domain.Route{}, 429
		case <-timer.C:
		}
		s.fillInFlight(ctx, table, requestID)
		if route, status := domain.PickRoute(table, stickyURL, s.region); status != 429 {
			return route, status
		}
	}
	return domain.Route{}, 429
}

// PickReplica is the ingress tier: the same rule with no session synthesis, no region (every
// replica is in this ingress's own VPC) and an already-opaque session key.
func (s *Service) PickReplica(ctx context.Context, model, sessionKey, requestID string) (domain.Route, error) {
	table, err := s.routes.Get(ctx, model)
	if err != nil || len(table) == 0 {
		// no-replica, not unhealthy. The gateway must not eject a whole network over one model
		// that has nowhere to go inside it.
		return domain.Route{}, domain.Deny(503, "no-replica")
	}
	table = s.oneKind(model, table)
	// This tier ejects nothing, so the failure counts are not read.
	stickyURL, _ := s.loadState(ctx, table, sessionKey, requestID)
	route, status := domain.PickRoute(table, stickyURL, "")
	if status == 429 {
		return domain.Route{}, domain.Deny(429, "at-capacity")
	}
	if status != 200 {
		return domain.Route{}, domain.Deny(503, "no-replica")
	}
	if sessionKey != "" {
		if err := s.sessions.Pin(ctx, sessionKey, route.EngineURL, StickyTTL); err != nil {
			s.log.Warn("replica pin failed", "rid", requestID, "err", err)
		}
	}
	if err := s.inFlight.Claim(ctx, route.EngineURL, requestID); err != nil {
		s.log.Warn("in-flight claim failed", "rid", requestID, "engine", route.EngineURL, "err", err)
	}
	return route, nil
}

// Release crosses a finished request off its engine. A vendor row claimed nothing.
func (s *Service) Release(ctx context.Context, route domain.Route, requestID string) {
	if route.IsProvider() {
		return
	}
	if err := s.inFlight.Release(ctx, route.EngineURL, requestID); err != nil {
		s.log.Warn("in-flight release failed", "engine", route.EngineURL, "rid", requestID, "err", err)
	}
}

// loadState fills each engine's InFlight and answers the session's pin and each engine's failure
// count, in one round trip. A store failure leaves the table as pushed and answers neither, so the
// pick degrades to the first healthy route rather than refusing over an unreadable counter.
func (s *Service) loadState(ctx context.Context, table []domain.Route, session, requestID string) (string, []int) {
	state, err := s.inFlight.PickState(ctx, session, engineURLs(table))
	if err != nil {
		s.log.Warn("engine state unavailable, falling back to the first healthy route", "rid", requestID, "err", err)
		return "", nil
	}
	for i := range table {
		table[i].InFlight = state.InFlight[i]
	}
	return state.Sticky, state.Failures
}

func engineURLs(table []domain.Route) []string {
	urls := make([]string, len(table))
	for i, r := range table {
		urls[i] = r.EngineURL
	}
	return urls
}

// fillInFlight re-reads the in-flight counts alone, for a pick waiting on room.
func (s *Service) fillInFlight(ctx context.Context, table []domain.Route, requestID string) {
	counts, err := s.inFlight.Counts(ctx, engineURLs(table))
	if err != nil {
		s.log.Warn("in-flight counts unavailable, falling back to the first healthy route", "rid", requestID, "err", err)
		return
	}
	for i := range table {
		table[i].InFlight = counts[i]
	}
}
