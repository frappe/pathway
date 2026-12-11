package middleware

import (
	"net/http"
	"slices"

	"github.com/bytedance/sonic"

	"github.com/frappe/pathway/internal/domain"
	"github.com/frappe/pathway/internal/service/metering"
	"github.com/frappe/pathway/internal/service/routing"
	"github.com/frappe/pathway/internal/service/transform"
)

func init() {
	Register("fallback", newFallback)
}

// fallback runs the stages below it again on the next model the caller named when the one serving
// cannot (domain.MovesModel), or is itself a fallback and refused the request. Below meter, so
// the request is billed once, on the model that answered; above retry, so a model's whole key ring
// is walked before the next model is tried. A fallback is the caller's choice, never the
// gateway's: only the models in the body's `fallbacks`, or the operator's list when the body asks
// for it (`server_fallbacks`), each granted to them like the first.
// Decided on the status line, so a stream that has begun is never moved. With no model left, the
// last answer is the client's. Every answer that is not the first model's says so in
// X-Grove-Fallback, and every held attempt leaves its line on the access log.
func newFallback(deps Deps) (Middleware, error) {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			state := From(r)
			// Only a JSON body names fallbacks, so anything that gets past here can be replayed.
			for len(state.Fallbacks) > 0 {
				marks := markAttempt(w, r)
				var winner routing.Decision
				var model string
				writer := &attemptWriter{ResponseWriter: w, again: func(status int, _ string) bool {
					// The model asked for is moved off only when it could not serve. A fallback is a
					// stand-in: whatever it refuses with, the next may take. The class is the
					// Outcome's, not this writer's: the proxy set it from the hop and retry
					// refined it from the body before the status came up to here.
					refused := state.Fallback != "" && status >= http.StatusBadRequest
					if r.Context().Err() != nil || !(domain.MovesModel(state.Outcome.Class) || refused) {
						return false
					}
					winner, model = nextFallback(deps, r, state)
					return model != ""
				}}
				serveAttempt(next, writer, r)
				if !writer.held.Load() {
					return
				}

				loser := state.Decision
				logAttempt(deps, r, state, marks.started, or(state.DeniedReason, state.Outcome.Reason), "model", model)
				// The loser's slot and its failure are settled here: meter only ever sees the
				// winner. Two models behind one ingress share its URL, and so the slot.
				ctx := withoutCancel(r.Context())
				if loser.EngineURL() != winner.EngineURL() {
					deps.Routing.Release(ctx, loser.Route, loser.RequestID)
				}
				deps.Metering.Record(ctx, metering.Report{
					Target:         loser.HealthTarget(),
					UpstreamStatus: statusText(state.Outcome.Status),
					Reason:         state.Outcome.Reason,
					Cut:            state.Outcome.Cut,
				})
				marks.restore(w, r, state)
				serveFallback(w, r, state, model, winner)
			}
			next.ServeHTTP(w, r)
		})
	}, nil
}

// serveFallback hands the request to a fallback model: its engine, a body that names it, and the
// header that tells the client who answered.
func serveFallback(w http.ResponseWriter, r *http.Request, state *State, model string, decision routing.Decision) {
	state.Decision, state.Fallback = decision, model
	replayBody(r, state)
	w.Header().Set("X-Grove-Fallback", model)
}

// nextFallback takes the fallbacks in order until one is the caller's to use, serves this path,
// takes what the request carries and has an engine to go to, and claims a slot on it. One passed
// over costs no dial and is not counted; domain.MaxFallbacks handed back spends the list, however
// long the operator's is. A blank model means the list is spent.
func nextFallback(deps Deps, r *http.Request, state *State) (routing.Decision, string) {
	// Read off the client's own bytes: the decoded body is the transforms' to change.
	sent := domain.SentInputs(state.Body)
	for len(state.Fallbacks) > 0 && state.FallbacksTried < domain.MaxFallbacks {
		model := state.Fallbacks[0]
		state.Fallbacks = state.Fallbacks[1:]
		decision, err := claimFallback(deps, r, state, model, sent)
		if err == nil {
			state.FallbacksTried++
			return decision, model
		}
		deps.Log.Info("fallback skipped", "rid", state.RequestID, "model", model, "err", err)
	}
	state.Fallbacks = nil
	return routing.Decision{}, ""
}

// claimFallback is one fallback's turn: the grant, then a slot on an engine of it, then its limits.
func claimFallback(deps Deps, r *http.Request, state *State, model string, sent []string) (routing.Decision, error) {
	if err := deps.Admission.Authorize(state.Identity, model); err != nil {
		return routing.Decision{}, err
	}
	// No session: the caller's pin is to an engine of the model they asked for.
	request := pickRequest(r, state, model, "")
	request.Inputs = sent
	decision, err := deps.Routing.Pick(r.Context(), request)
	if err != nil {
		return routing.Decision{}, err
	}
	// Counted after the pick: a fallback that does not serve this path, or has nowhere to go, is
	// passed over on every failure of the first model and must not use up its limit each time.
	// The team's limits on this model, not the first one's: a fallback at its ceiling is skipped
	// like one not granted. The key's own count once, with the first model admitted.
	admit := deps.Admission.AdmitFallback
	if state.OverLimit != nil {
		admit = deps.Admission.Admit
	}
	if err := admit(r.Context(), state.Identity, model); err != nil {
		deps.Routing.Release(withoutCancel(r.Context()), decision.Route, decision.RequestID)
		return routing.Decision{}, err
	}
	state.OverLimit = nil
	return decision, nil
}

// fallbackModels reads the body's `fallbacks` and `server_fallbacks`: the caller's own list, or
// the switch that asks for the operator's. Refused rather than trimmed when the list is not a
// short list of names: a caller who named a fallback should learn it would never be tried. Both
// fields together are refused whatever the switch says: one list or the other.
func fallbackModels(body transform.Body) (models []string, server bool, err error) {
	raw, named := body["fallbacks"]
	rawServer, asked := body["server_fallbacks"]
	switch {
	case named && asked:
		return nil, false, domain.Deny(http.StatusBadRequest, "fallbacks and server_fallbacks cannot both be set")
	case asked && sonic.Unmarshal(rawServer, &server) != nil:
		return nil, false, domain.Deny(http.StatusBadRequest, "server_fallbacks must be true or false")
	case !named:
		return nil, server, nil
	}
	if sonic.Unmarshal(raw, &models) != nil || len(models) > domain.MaxFallbacks || slices.Contains(models, "") {
		return nil, false, domain.Deny(http.StatusBadRequest,
			"fallbacks must be a list of at most "+itoa(domain.MaxFallbacks)+" model names")
	}
	return models, false, nil
}

// rewriteBody makes the decoded body the upstream's: without `fallbacks` and `server_fallbacks`,
// the gateway's own fields, and naming the fallback when one is serving. The client's bytes go on
// untouched when none applies.
func rewriteBody(r *http.Request, state *State) {
	_, named := state.Body["fallbacks"]
	_, asked := state.Body["server_fallbacks"]
	if !named && !asked && state.Fallback == "" {
		return
	}
	delete(state.Body, "fallbacks")
	delete(state.Body, "server_fallbacks")
	if state.Fallback != "" {
		state.Body["model"], _ = sonic.Marshal(state.Fallback)
	}
	if encoded, err := sonic.Marshal(state.Body); err == nil {
		restoreBody(r, encoded)
	}
}

// replayBody puts the client's body back for another attempt, decoded afresh: the transforms are
// not idempotent.
func replayBody(r *http.Request, state *State) {
	state.Body = nil
	_ = sonic.Unmarshal(state.Raw, &state.Body)
	restoreBody(r, state.Raw)
	rewriteBody(r, state)
}
