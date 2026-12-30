package middleware

import (
	"bytes"
	"context"
	"crypto/subtle"
	"errors"
	"io"
	"log/slog"
	"maps"
	"math"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bytedance/sonic"

	"github.com/frappe/pathway/internal/domain"
	"github.com/frappe/pathway/internal/service/metering"
	"github.com/frappe/pathway/internal/service/routing"
	"github.com/frappe/pathway/internal/service/transform"
	"github.com/frappe/pathway/internal/service/vendor"
	"github.com/frappe/pathway/internal/transport/http/proxy"
	"github.com/frappe/pathway/internal/transport/respond"
)

func init() {
	Register("recover", newRecover)
	Register("accesslog", newAccessLog)
	Register("drain", newDrain)
	Register("auth", newAuth)
	Register("quota", newQuota)
	Register("body", newBody)
	Register("modelaccess", newModelAccess)
	Register("route", newRoute)
	Register("meter", newMeter)
	Register("transform", newTransform)
	Register("upstreamauth", newUpstreamAuth)
	Register("ingressauth", newIngressAuth)
	Register("pick", newPick)
}

// recover answers a panic instead of dropping the connection. Outermost, so it covers every stage
// below including the ones that write the response.
func newRecover(deps Deps) (Middleware, error) {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if p := recover(); p != nil {
					// ErrAbortHandler is net/http's own way of saying "this connection is going
					// away"; logging it as a crash would fill the log with client disconnects.
					if errors.Is(p.(error), http.ErrAbortHandler) {
						panic(p)
					}
					// The rid is on the answer, not the context: accesslog, one stage down, minted it on a
					// request this stage never saw.
					deps.Log.Error("panic serving request", "rid", w.Header().Get("X-Request-Id"), "path", r.URL.Path, "panic", p)
					respond.Error(w, http.StatusInternalServerError, "gateway error")
				}
			}()
			next.ServeHTTP(w, r)
		})
	}, nil
}

// accesslog times the request and writes the one durable line per request. It also creates the
// State, being the outermost stage that needs one.
func newAccessLog(deps Deps) (Middleware, error) {
	access := deps.AccessLog()
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Already inside an accesslog: a listener wraps its whole mux in one, and the data
			// chain carries its own. One line per request — the outermost wins.
			if !From(r).Started.IsZero() {
				next.ServeHTTP(w, r)
				return
			}
			r, state := newState(r)
			// Set before any stage can refuse, so a denial carries it as well as a completion. One
			// name everywhere — the answer, the hop, the engine's log — so one grep finds it.
			w.Header().Set("X-Request-Id", state.RequestID)
			recorder := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
			meta, metaErr := domain.ParseMetadata(r.Header.Get("X-Grove-Metadata"))
			state.Meta = meta

			// Deferred: a client hanging up mid-stream unwinds this stage through
			// http.ErrAbortHandler, which recover deliberately re-panics. A request served
			// until the moment it was abandoned still owes its line — the upstream generated
			// and billed whatever it had, and a log that silently drops those requests is one
			// that cannot be reconciled against the bill.
			defer func() {
				attrs := []slog.Attr{
					slog.String("remote", ClientIP(r)),
					slog.String("method", r.Method),
					slog.String("path", r.URL.Path),
					slog.Int("status", recorder.status),
					slog.Int64("bytes", recorder.written),
					slog.String("user_agent", or(r.UserAgent(), "-")),
					slog.Int("attempts", state.Attempts),
					slog.String("key", or(state.Identity.Prefix(), "-")),
					slog.String("team", or(state.Identity.Key.Team, "-")),
					slog.String("model", or(state.Model, "-")),
					slog.String("fallback", or(state.Fallback, "-")),
					slog.String("rid", state.RequestID),
					slog.String("upstream", or(state.Decision.EngineURL(), "-")),
					slog.String("upstream_rid", or(state.Outcome.UpstreamRID, "-")),
					slog.String("deployment", or(state.Decision.Route.Deployment, "-")),
					slog.String("engine", or(state.Outcome.Deployment, "-")),
					slog.String("served_model", servedModel(state)),
					slog.Int("upstream_status", state.Outcome.Status),
					slog.Int("upstream_attempts", state.Outcome.UpstreamAttempts),
					slog.String("retry_after", or(state.Outcome.RetryAfter, "-")),
					slog.String("reason", or(state.DeniedReason, state.Outcome.Reason)),
					slog.String("cut", or(state.Outcome.Cut, "-")),
					slog.String("failure_class", or(state.Outcome.Class, "-")),
				}
				attrs = append(attrs, counts(state, r)...)
				attrs = append(attrs, timing(state, state.Started, recorder.firstByte)...)
				if len(state.Redacted) > 0 {
					attrs = append(attrs, slog.String("redacted", strings.Join(state.Redacted, ",")))
				}
				if len(state.Meta) > 0 {
					attrs = append(attrs, metaGroup(state.Meta))
				}
				if state.Form != nil {
					attrs = append(attrs, state.Form.settings())
				}
				access.LogAttrs(r.Context(), slog.LevelInfo, "access", attrs...)
			}()

			if metaErr != nil {
				Deny(recorder, r, domain.Deny(http.StatusBadRequest, "X-Grove-Metadata: "+metaErr.Error()))
				return
			}
			next.ServeHTTP(recorder, r)
		})
	}, nil
}

// counts is the request by size: its body's bytes as the client sent them (an upload's is the
// whole form's, -1 when chunked), whether that body asked for a stream (a non-boolean reads
// false), and the tokens the upstream reported. Each is absent when there was nothing to read it
// from: no body, no usage line.
func counts(state *State, r *http.Request) []slog.Attr {
	var attrs []slog.Attr
	switch {
	case state.Raw != nil:
		attrs = append(attrs, slog.Int("request_bytes", len(state.Raw)))
	case state.Form != nil:
		attrs = append(attrs, slog.Int64("request_bytes", r.ContentLength))
	}
	if state.Body != nil {
		var stream bool
		_ = sonic.Unmarshal(state.Body["stream"], &stream)
		attrs = append(attrs, slog.Bool("stream", stream))
	}
	if usage, ok := domain.ParseSplitUsage([]byte(state.Outcome.UsageStart), []byte(state.Outcome.Usage)); ok {
		attrs = append(attrs, slog.Group("tokens",
			slog.Int("prompt", usage.Prompt), slog.Int("completion", usage.Completion), slog.Int("cached", usage.Cached)))
	}
	return attrs
}

// metaGroup is the caller's tags as one `meta` object, keys sorted so equal tags log alike.
func metaGroup(meta map[string]string) slog.Attr {
	attrs := make([]any, 0, len(meta))
	for _, key := range slices.Sorted(maps.Keys(meta)) {
		attrs = append(attrs, slog.String(key, meta[key]))
	}
	return slog.Group("meta", attrs...)
}

// drain answers while the process is shutting down or in maintenance. In-flight requests are past
// this stage and stay past it; a new one gets a real message with a retry hint rather than a reset.
// Everything it lets through is counted, so the control plane can wait for zero.
func newDrain(deps Deps) (Middleware, error) {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if deps.Drain != nil && deps.Drain.Draining() {
				refuse(w, r, "draining", "5", "gateway is restarting, retry shortly")
				return
			}
			// Counted BEFORE the check: a request that saw maintenance off is already in the count
			// any reader who turned it on sees afterwards.
			if deps.InFlight != nil {
				deps.InFlight.Add(1)
				defer deps.InFlight.Add(-1)
			}
			if deps.Maintenance != nil && deps.Maintenance() {
				refuse(w, r, "maintenance", "30", "gateway is under maintenance, retry shortly")
				return
			}
			next.ServeHTTP(w, r)
		})
	}, nil
}

func refuse(w http.ResponseWriter, r *http.Request, reason, retryAfter, message string) {
	state := From(r)
	state.Denied, state.DeniedReason = http.StatusServiceUnavailable, reason
	w.Header().Set("Retry-After", retryAfter)
	w.Header().Set("Connection", "close")
	respond.TypedErrorFor(w, r, http.StatusServiceUnavailable, reason, message)
}

// Credential is the caller's key however their SDK spells it: Authorization Bearer, or the
// x-api-key header every Anthropic SDK sends instead. Normalised to the Bearer form so one
// admission path serves both dialects' clients.
func Credential(r *http.Request) string {
	if authorization := r.Header.Get("Authorization"); authorization != "" {
		return authorization
	}
	if key := r.Header.Get("x-api-key"); key != "" {
		return "Bearer " + key
	}
	return ""
}

// auth resolves the caller: bearer → key → group, once, into the State.
func newAuth(deps Deps) (Middleware, error) {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			identity, err := deps.Admission.Identify(r.Context(), Credential(r))
			if err != nil {
				Deny(w, r, err)
				return
			}
			From(r).Identity = identity
			next.ServeHTTP(w, r)
		})
	}, nil
}

// quota honours the geography pin, the team's allowed addresses, the credit flag the control plane
// pushed, and the cap this box counts against — all read off the key record, before the body is.
// The rate limits are per model, so they wait for the body: modelaccess counts them.
func newQuota(deps Deps) (Middleware, error) {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			identity := From(r).Identity
			if err := domain.GeographyDenial(identity.Key, deps.Geography); err != nil {
				Deny(w, r, err)
				return
			}
			if err := domain.AddressDenial(identity.Key, ClientIP(r)); err != nil {
				Deny(w, r, err)
				return
			}
			if err := domain.ExhaustedDenial(identity.Key); err != nil {
				Deny(w, r, err)
				return
			}
			next.ServeHTTP(w, r)
		})
	}, nil
}

// bodyReadTimeout bounds how long the gateway waits for the body it reads itself. ReadHeaderTimeout
// stops at the headers, so without it a client that drips its body holds a goroutine and up to
// max_body_bytes of buffer for as long as it likes. A var so a test can lower it.
var bodyReadTimeout = 60 * time.Second

// body reads and decodes the request body, bounded. The model and the session hint come out of it,
// and every stage below reads them from the State rather than parsing again.
func newBody(deps Deps) (Middleware, error) {
	limit := func() int64 {
		if deps.MaxBodyBytes == nil {
			return 32 << 20
		}
		if configured := deps.MaxBodyBytes(); configured > 0 {
			return configured
		}
		return 32 << 20
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			state := From(r)
			maxBytes := limit()

			// A WebSocket upgrade carries no body, so the model comes from the query string — where
			// the OpenAI realtime API puts it. Nothing reads or restores the body here: stamping
			// Content-Length on an upgrade breaks the handshake.
			if isUpgrade(r) {
				query := r.URL.Query()
				state.Model = strings.TrimSpace(query.Get("model"))
				state.Session = strings.TrimSpace(query.Get("user"))
				applySessionHeader(r, state)
				serveNamed(next, w, r, state)
				return
			}

			// Only around what this stage reads, cleared before the hop: the rest of a multipart
			// upload streams through the proxy, where a client-side timeout would read as the
			// upstream failing. Not supported on a recorder, which is fine — nothing drips there.
			// ponytail: an upload's tail past its model field is still unbounded in time.
			reading := http.NewResponseController(w)
			_ = reading.SetReadDeadline(time.Now().Add(bodyReadTimeout))
			// Cleared only on success: after a failed read the deadline must stay, or the server
			// waits out the rest of the stalled body before the refusal goes out.
			doneReading := func(err error) {
				if err == nil {
					_ = reading.SetReadDeadline(time.Time{})
				}
			}

			// A multipart body gives up its fields without being materialised and is forwarded as it
			// arrived. It never becomes a transform.Body, so the transform stage below skips it
			// rather than re-encoding a form as JSON.
			if boundary := multipartBoundary(r); boundary != "" {
				if r.ContentLength > maxBytes {
					Deny(w, r, domain.Deny(http.StatusRequestEntityTooLarge, "request body too large"))
					return
				}
				model, session, form, err := readMultipart(w, r, boundary, maxBytes, deps.Log.With("rid", state.RequestID))
				doneReading(err)
				if err != nil {
					denyUnreadableBody(w, r, err)
					return
				}
				state.Model, state.Session, state.Form = model, session, &formFields{values: form}
				applySessionHeader(r, state)
				serveNamed(next, w, r, state)
				return
			}

			raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBytes))
			doneReading(err)
			if err != nil {
				denyUnreadableBody(w, r, err)
				return
			}
			_ = r.Body.Close()

			// Only the model is this stage's to judge: a body it cannot be read out of has nowhere
			// to go. What else the body says is the engine's to reject.
			state.Raw = raw
			var decoded transform.Body
			if len(raw) > 0 && sonic.Unmarshal(raw, &decoded) != nil {
				Deny(w, r, domain.Deny(http.StatusBadRequest, "request body is not a JSON object"))
				return
			}
			state.Body = decoded
			state.Model = stringField(decoded, "model")
			state.Session = stringField(decoded, "user")
			if state.Fallbacks, err = fallbackModels(decoded); err != nil {
				Deny(w, r, err)
				return
			}
			applySessionHeader(r, state)
			restoreBody(r, raw)
			rewriteBody(r, state)
			serveNamed(next, w, r, state)
		})
	}, nil
}

// serveNamed hands on a request that names its model. One that names none cannot be routed, and
// the grant check's 403 for a model called "" would send the caller looking at their access.
func serveNamed(next http.Handler, w http.ResponseWriter, r *http.Request, state *State) {
	if state.Model == "" {
		Deny(w, r, domain.Deny(http.StatusBadRequest, "request names no model"))
		return
	}
	next.ServeHTTP(w, r)
}

// modelaccess is the grant check — the same decision /v1/models filters its list with — then the
// caps on sessions open at once, and then the rate limits, which are per
// model and so could not run before the body: a request refused
// the model does not use up a slot. A fallback is counted on its own model (nextFallback), so a
// model over its limit is not refused here while the caller named others: route asks those first.
func newModelAccess(deps Deps) (Middleware, error) {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			state := From(r)
			if err := deps.Admission.Authorize(state.Identity, state.Model); err != nil {
				Deny(w, r, err)
				return
			}
			// Before the rate limits: one refused at the cap on sessions open at once counts as no
			// request. Fallbacks are not asked: the slot is the request's, whichever model serves it.
			closed, err := deps.Admission.OpenSession(state.Identity, state.Model)
			if err != nil {
				Deny(w, r, err)
				return
			}
			// This handler returns when the request ends: the answer sent, a stream closed, a
			// realtime session over or its handshake refused.
			defer closed()
			if err := deps.Admission.Admit(r.Context(), state.Identity, state.Model); err != nil {
				// ponytail: a key's own limit holds on every model, yet each fallback is still asked
				// and refused by it (MaxFallbacks store calls). Tell the two apart here if that costs.
				var denial domain.Denial
				if len(state.Fallbacks) == 0 || !errors.As(err, &denial) || denial.Status != http.StatusTooManyRequests {
					Deny(w, r, err)
					return
				}
				state.OverLimit = err
			}
			next.ServeHTTP(w, r)
		})
	}, nil
}

// route picks an engine and claims an in-flight slot on it. Everything below must give that slot
// back, which is meter's job and why meter sits directly under this.
func newRoute(deps Deps) (Middleware, error) {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			state, started := From(r), time.Now()
			// A model over its limit is not picked: its refusal goes the way a refused pick does.
			decision, err := routing.Decision{}, state.OverLimit
			if err == nil {
				request := pickRequest(r, state, state.Model, state.Session)
				request.Efforts = domain.SentEfforts(state.Body)
				decision, err = deps.Routing.Pick(r.Context(), request)
			}
			// A model with nowhere to go hands the request to the caller's fallbacks before any
			// dial; a pick refused for the request's own fault (the wrong surface) does not, nor
			// one whose client has left.
			var denial domain.Denial
			if r.Context().Err() == nil && errors.As(err, &denial) && domain.MovesModel(domain.FailureClass(denial.Status, nil)) {
				if winner, model := nextFallback(deps, r, state); model != "" {
					logAttempt(deps, r, state, started, denial.Reason, "model", model)
					serveFallback(w, r, state, model, winner)
					decision, err = winner, nil
				}
			}
			if err != nil {
				Deny(w, r, err)
				return
			}
			state.Decision = decision

			// Outbound: canonical over anything the client sent. vLLM adopts X-Request-Id as its own
			// request id; an ingress carries it on unchanged.
			r.Header.Set("X-Request-Id", decision.RequestID)
			next.ServeHTTP(w, r)
		})
	}, nil
}

// pickRequest asks for an engine of `model` on this request's surface.
func pickRequest(r *http.Request, state *State, model, session string) routing.Request {
	return routing.Request{
		Model:     model,
		Session:   session,
		MeterID:   state.Identity.MeterID,
		KeyPrefix: state.Identity.Prefix(),
		Path:      r.URL.Path,
		Dialect:   respond.Dialect(r.Context()),
		// Off the client's own bytes: the decoded body is the transforms' to change.
		Tools:     domain.SentTools(state.Body),
		RequestID: state.RequestID,
	}
}

// meter releases the slot and records what the request cost. Deferred, so it runs on a panic, a
// client disconnect and a dead upstream alike — the cases a metering call placed after the proxy
// would miss, and the ones that leave an engine counted as busy.
func newMeter(deps Deps) (Middleware, error) {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			state := From(r)
			upgraded := isUpgrade(r)
			if upgraded && deps.RealtimeWG != nil {
				deps.RealtimeWG.Add(1)
			}
			// The request's own context is cancelled the moment the client hangs up, which is
			// exactly when this matters most. context.WithoutCancel keeps the store call alive.
			ctx := withoutCancel(r.Context())
			// A realtime session is billed as it runs: a gateway that dies under one has charged
			// all but its last tick. billed is the seconds charged so far.
			var billed struct {
				sync.Mutex
				seconds int64
				parts   int
				closed  bool
			}
			if upgraded && strings.TrimRight(r.URL.Path, "/") == "/v1/realtime" {
				state.Tick = func() {
					billed.Lock()
					defer billed.Unlock()
					pricing := state.Decision.Route.Pricing
					// Only seconds whose price is a whole nano-USD: the control plane allows for
					// truncation once per request, and a part is not one.
					seconds := int64(time.Since(state.Outcome.UpgradedAt)/time.Second) - billed.seconds
					seconds -= seconds % pricing.Table().ExactStep("audio_seconds", pricing.Rates)
					if billed.closed || seconds <= 0 {
						return
					}
					billed.parts++
					billed.seconds += seconds
					deps.Metering.Record(ctx, metering.Report{
						RequestID:      state.RequestID,
						Part:           billed.parts,
						Prefix:         state.Identity.Prefix(),
						MeterID:        state.Identity.MeterID,
						Model:          state.ServingModel(),
						Pricing:        pricing,
						Budget:         state.Identity.Key.Budget,
						UpstreamStatus: statusText(http.StatusSwitchingProtocols),
						Duration:       time.Duration(seconds) * time.Second,
					})
				}
			}
			defer func() {
				if upgraded && deps.RealtimeWG != nil {
					defer deps.RealtimeWG.Done()
				}
				deps.Routing.Release(ctx, state.Decision.Route, state.Decision.RequestID)
				// What the parts left of the session; all of it when none was billed.
				var dur time.Duration
				if !state.Outcome.UpgradedAt.IsZero() && state.Tick != nil {
					billed.Lock()
					billed.closed = true
					dur = time.Since(state.Outcome.UpgradedAt) - time.Duration(billed.seconds)*time.Second
					billed.Unlock()
				}
				deps.Metering.Record(ctx, metering.Report{
					RequestID:      state.RequestID,
					Prefix:         state.Identity.Prefix(),
					MeterID:        state.Identity.MeterID,
					Model:          state.ServingModel(),
					Usage:          state.Outcome.Usage,
					UsageStart:     state.Outcome.UsageStart,
					Passes:         vendor.Of(state.Decision.Route).BilledPasses(),
					Pricing:        state.Decision.Route.Pricing,
					Budget:         state.Identity.Key.Budget,
					Holders:        domain.Holders(state.Identity.Key, state.ServingModel()),
					Target:         state.Decision.HealthTarget(),
					UpstreamStatus: statusText(state.Outcome.Status),
					Reason:         state.Outcome.Reason,
					Cut:            state.Outcome.Cut,
					Duration:       dur,
				})
			}()
			next.ServeHTTP(w, r)
		})
	}, nil
}

// transform runs the registered body rewrites and re-encodes only if one of them changed something.
func newTransform(deps Deps) (Middleware, error) {
	if deps.Transform == nil {
		return passthrough, nil
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			state := From(r)
			// An upgrade carries the model in the query and a multipart upload in a form field;
			// neither has a JSON body, so the body transform chain below never runs on them.
			rewriteQueryModel(r, state.Decision.Route.UpstreamModel)
			if state.Body == nil {
				route := state.Decision.Route
				rewriteMultipartModel(r, route.UpstreamModel, vendor.Of(route).RefusedFormats(), state.Form)
				next.ServeHTTP(w, r)
				return
			}
			var changes []string
			changed, err := deps.Transform.Apply(transform.Context{
				Path:           r.URL.Path,
				RequestID:      state.RequestID,
				UpstreamModel:  state.Decision.Route.UpstreamModel,
				Team:           state.Identity.Key.Team,
				Provider:       state.Decision.Route.IsProvider(),
				Vendor:         state.Decision.Route.Vendor,
				SkipQuirks:     state.Decision.Route.SkipQuirks,
				Set:            state.Decision.Route.Body,
				Fallback:       state.Fallback != "",
				Efforts:        state.Decision.Route.SupportedReasoningEfforts,
				FallbackEffort: state.Decision.Route.FallbackReasoningEffort,
				Changed:        &changes,
			}, state.Body)
			if err != nil {
				deps.Log.Error("request transform failed", "rid", state.RequestID, "path", r.URL.Path, "err", err)
				Deny(w, r, domain.Deny(http.StatusInternalServerError, "gateway error"))
				return
			}
			// Per attempt: a fallback to another vendor is not what the first one was sent.
			w.Header().Del("X-Grove-Changed")
			if len(changes) > 0 {
				w.Header().Set("X-Grove-Changed", strings.Join(changes, ", "))
			}
			if changed {
				encoded, err := sonic.Marshal(state.Body)
				if err != nil {
					Deny(w, r, domain.Deny(http.StatusInternalServerError, "gateway error"))
					return
				}
				restoreBody(r, encoded)
			}
			next.ServeHTTP(w, r)
		})
	}, nil
}

// rewriteQueryModel puts the upstream's own id in the query, where the realtime API carries it.
// The body form of this is the modelmap transform; both are blank-safe, and blank is every route
// we run ourselves. Untouched when the caller named no model — inventing one would send a request
// they did not make, and an upgrade with no model has already been refused above.
func rewriteQueryModel(r *http.Request, upstreamModel string) {
	if upstreamModel == "" {
		return
	}
	query := r.URL.Query()
	if query.Get("model") == "" {
		return
	}
	query.Set("model", upstreamModel)
	r.URL.RawQuery = query.Encode()
}

// upstreamauth swaps the client's key for the target's own and sets the headers the hop needs. The
// client's credential never reaches an engine.
func newUpstreamAuth(deps Deps) (Middleware, error) {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			state := From(r)
			// The caller may have authenticated with either header; neither may travel onward. Nor
			// may the gateway's own client headers: they are read here, not relayed.
			r.Header.Del("Authorization")
			r.Header.Del("x-api-key")
			r.Header.Del("X-Grove-Metadata")
			r.Header.Del("X-Grove-Session")
			// Only an ingress is sent these, by engineAuth; anything else would only ignore a
			// client-supplied value — vLLM adopts X-Request-Id and nothing else.
			r.Header.Del("X-Grove-Model")
			r.Header.Del("X-Grove-Session-Key")
			// This is the edge, so a client-sent forwarding header is a claim, not a fact.
			// Overwritten rather than appended: the appending form leaves the caller's entries in
			// front of ours.
			r.Header.Set("X-Forwarded-For", ClientIP(r))
			r.Header.Set("X-Real-IP", ClientIP(r))
			if state.Decision.Route.IsProvider() {
				vendorAuth(r, state)
			} else {
				engineAuth(r, state)
			}
			next.ServeHTTP(w, r)
		})
	}, nil
}

// ingressauth proves the caller is a gateway. Third layer on a hop that already carries verified
// server TLS and a firewall — and the only one this process can check itself.
func newIngressAuth(deps Deps) (Middleware, error) {
	want := []byte(deps.IngressToken)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got := []byte(domain.Bearer(r.Header.Get("Authorization")))
			// A blank configured token refuses everything rather than waving callers through: that
			// is what a misrendered env file looks like, and it would open every engine in the VPC.
			if len(want) == 0 || subtle.ConstantTimeCompare(got, want) != 1 {
				failIngress(w, r, http.StatusUnauthorized, "not-a-gateway")
				return
			}
			next.ServeHTTP(w, r)
		})
	}, nil
}

// pick is the ingress's routing stage: model and session key off headers the gateway set, no body
// read at all. It also releases, because an ingress has no metering to hang that on.
func newPick(deps Deps) (Middleware, error) {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			state := From(r)
			// The gateway's id, adopted over the one this box minted: one grep crosses both logs, and
			// the caller is an authenticated gateway, not a client. Read first, so a refusal below is
			// attributable too.
			if rid := r.Header.Get("X-Request-Id"); rid != "" {
				state.RequestID = rid
				w.Header().Set("X-Request-Id", rid)
			}
			state.Model = r.Header.Get("X-Grove-Model")
			if state.Model == "" {
				failIngress(w, r, http.StatusBadRequest, "no-model")
				return
			}
			sessionKey := r.Header.Get("X-Grove-Session-Key")
			requestID := state.RequestID

			route, err := deps.Routing.PickReplica(r.Context(), state.Model, sessionKey, requestID)
			if err != nil {
				var denial domain.Denial
				if !errors.As(err, &denial) {
					denial = domain.Deny(http.StatusServiceUnavailable, "no-replica")
				}
				failIngress(w, r, denial.Status, denial.Reason)
				return
			}
			state.Decision = routing.Decision{Route: route, RequestID: requestID, Key: deps.Routing.PickKey(route.Keyring())}

			// Stamped before the request leaves, so it is set whatever status the engine comes back
			// with. The gateway reads it off the response to attribute usage to a placement it
			// never chose.
			w.Header().Set("X-Grove-Engine", or(route.Deployment, "-"))
			defer func() {
				deps.Routing.Release(withoutCancel(r.Context()), route, requestID)
			}()
			next.ServeHTTP(w, r)
		})
	}, nil
}

// failIngress answers with a NAMED reason. The gateway ejects a whole network on a connection
// failure or a 502/504 and must NOT eject one on a no-replica 503, or a single unplaced model takes
// the network out of rotation for every other model on it.
func failIngress(w http.ResponseWriter, r *http.Request, status int, reason string) {
	state := From(r)
	state.Denied, state.DeniedReason = status, reason
	w.Header().Set("X-Grove-Reason", reason)
	respond.Status(w, status, map[string]any{
		"error": map[string]any{"message": reason, "type": "grove_ingress"},
	})
}

// Deny answers a refusal and leaves its status and reason on the access line.
func Deny(w http.ResponseWriter, r *http.Request, err error) {
	var denial domain.Denial
	if errors.As(err, &denial) {
		state := From(r)
		// A store read the leaving client cancelled is not our 503, and nobody is there to answer.
		// A 503 that was decided, or a store that failed on its own, stays ours.
		if errors.Is(denial, context.Canceled) {
			state.Denied, state.DeniedReason = proxy.StatusClientClosed, "client closed request"
			state.Outcome.Class = domain.ClassCancelled
			w.WriteHeader(proxy.StatusClientClosed)
			return
		}
		state.Denied, state.DeniedReason = denial.Status, denial.Reason
	}
	respond.DenialFor(w, r, err)
}

func passthrough(next http.Handler) http.Handler { return next }

// restoreBody puts a fully-read body back on the request so the proxy can forward it.
// isUpgrade reports whether the client asked to switch protocols. Connection is a comma list and
// both header values are case-insensitive, so neither can be compared directly.
func isUpgrade(r *http.Request) bool {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return false
	}
	for _, value := range r.Header.Values("Connection") {
		for _, token := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
				return true
			}
		}
	}
	return false
}

func denyUnreadableBody(w http.ResponseWriter, r *http.Request, err error) {
	Deny(w, r, unreadableBody(err))
}

// unreadableBody is the refusal for a body that could not be read, by what stopped the read.
func unreadableBody(err error) domain.Denial {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return domain.Deny(http.StatusRequestEntityTooLarge, "request body too large")
	}
	var timeout net.Error
	if errors.As(err, &timeout) && timeout.Timeout() {
		return domain.Deny(http.StatusRequestTimeout, "request body not received in time")
	}
	return domain.Deny(http.StatusBadRequest, "could not read request body")
}

// applySessionHeader lets an explicit header beat the body's `user`, which is a best-effort hint.
func applySessionHeader(r *http.Request, state *State) {
	if header := strings.TrimSpace(r.Header.Get("X-Grove-Session")); header != "" {
		state.Session = header
	}
}

// restoreBody puts raw back as the request's body. GetBody lets the transport send it again when an
// upstream closed the connection without taking the request (an HTTP/2 GOAWAY).
func restoreBody(r *http.Request, raw []byte) {
	r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(raw)), nil }
	r.Body, _ = r.GetBody()
	r.ContentLength = int64(len(raw))
	// A stale Content-Length header would contradict the body a transform just resized.
	r.Header.Set("Content-Length", itoa(len(raw)))
}

func stringField(body transform.Body, name string) string {
	raw, ok := body[name]
	if !ok {
		return ""
	}
	var value string
	if err := sonic.Unmarshal(raw, &value); err != nil {
		return ""
	}
	return value
}

// statusRecorder remembers what was answered, for the access line.
type statusRecorder struct {
	http.ResponseWriter
	status  int
	written int64
	wrote   bool
	// firstByte is when the first body byte left — what TTFT means on a streaming response,
	// and the number a log store can aggregate that total time hides.
	firstByte time.Time
}

func (s *statusRecorder) WriteHeader(status int) {
	if !s.wrote {
		s.status, s.wrote = status, true
	}
	s.ResponseWriter.WriteHeader(status)
}

func (s *statusRecorder) Write(p []byte) (int, error) {
	s.wrote = true
	if s.firstByte.IsZero() {
		s.firstByte = time.Now()
	}
	n, err := s.ResponseWriter.Write(p)
	s.written += int64(n)
	return n, err
}

// gatewayPhases are the stages that do work on a request, in chain order, each named on the line
// when the request reached it. Every other stage, and the glue between stages, is `other`.
var gatewayPhases = []string{"ingressauth", "pick", "auth", "quota", "guardrail", "route", "fallback", "retry", "transform", "upstreamauth"}

// timing is where the request's time went, in three groups. `latency` splits the total into the
// client's upload, the gateway's and the upstream's. `gateway` names the stages that did work,
// `respond` for the gateway's own handling between the upstream's first byte and the client's, and
// `other` for every stage and gap not named. `hop` is the upstream hop's legs (`upstream` is taken:
// the target URL). `started` is the request's on the access line and the attempt's on its own;
// clientFirstByte is zero on an attempt line, whose answer the client never received, which leaves
// `ttfb_ms` and `respond` off it.
func timing(state *State, started, clientFirstByte time.Time) []slog.Attr {
	now := time.Now()
	total := now.Sub(started)
	// Only the handler was reached below accesslog — the listener's own routes: a probe, an admin
	// call, a host-mismatch 404 — and nothing was dialled: no shares to split, so the total alone
	// rather than zeros on every probe. A line through the data chain always has drain's mark.
	if _, bare := state.Entered["handler"]; bare && len(state.Entered) == 1 && state.Outcome.Hop == nil {
		return []slog.Attr{slog.Group("latency", slog.Float64("total_ms", ms(total)))}
	}
	var legs proxy.Legs
	if state.Outcome.Hop != nil {
		legs = state.Outcome.Hop.Legs()
	}
	own := stageTimes(state, now)
	// The body stage is the wait for the client's upload, nobody's share but the client's. An
	// attempt began after it.
	var upload time.Duration
	if at, reached := state.Entered["body"]; reached && !at.Before(started) {
		upload = own["body"]
	}
	// respond is the gateway's own, between the upstream's first body byte and the client's. It
	// falls inside the hop's span, so it comes out of the upstream's share: the shares sum.
	var respond time.Duration
	if !clientFirstByte.IsZero() && !legs.First.IsZero() {
		respond = max(clientFirstByte.Sub(legs.First), 0)
	}
	upstream := max(legs.Total-respond, 0)
	gateway := max(total-upstream-upload, 0)

	latency := []any{
		slog.Float64("total_ms", ms(total)),
		slog.Float64("upload_ms", ms(upload)),
		slog.Float64("gateway_ms", ms(gateway)),
		slog.Float64("upstream_ms", ms(upstream)),
	}
	if !clientFirstByte.IsZero() {
		latency = append(latency, slog.Float64("ttfb_ms", ms(clientFirstByte.Sub(started))))
	}
	// A vendor that sends no clock reads "-", as every absent value on the line does; its own 0 stays 0.
	if state.Outcome.UpstreamTimed {
		latency = append(latency, slog.Int("vendor_ms", state.Outcome.UpstreamMS))
	} else {
		latency = append(latency, slog.String("vendor_ms", "-"))
	}

	var named time.Duration
	phases := make([]any, 0, len(gatewayPhases)+2)
	for _, name := range gatewayPhases {
		if d, reached := own[name]; reached {
			phases = append(phases, slog.Float64(name, ms(d)))
			named += d
		}
	}
	if !clientFirstByte.IsZero() && !legs.First.IsZero() {
		phases = append(phases, slog.Float64("respond", ms(respond)))
		named += respond
	}
	phases = append(phases, slog.Float64("other", ms(max(gateway-named, 0))))

	attrs := []slog.Attr{slog.Group("latency", latency...), slog.Group("gateway", phases...)}
	if state.Outcome.Hop != nil {
		attrs = append(attrs, slog.Group("hop",
			slog.Bool("reused", legs.Reused),
			slog.Float64("connect", ms(legs.Connect)), slog.Float64("tls", ms(legs.TLS)),
			slog.Float64("send", ms(legs.Send)), slog.Float64("wait", ms(legs.Wait)), slog.Float64("stream", ms(legs.Stream)),
			slog.Int("chunks", legs.Chunks), slog.Float64("gap_max", ms(legs.GapMax)),
		))
	}
	return attrs
}

// ms is a duration in milliseconds to the microsecond: what a log store sums, and what reads as a
// number rather than as scientific notation.
func ms(d time.Duration) float64 { return math.Round(float64(d.Microseconds())) / 1000 }

// stageTimes is each stage's own time: from when the request reached it to when it reached the
// next, the last one reached running to now.
func stageTimes(state *State, now time.Time) map[string]time.Duration {
	type mark struct {
		name string
		at   time.Time
	}
	marks := make([]mark, 0, len(state.Entered))
	for name, at := range state.Entered {
		marks = append(marks, mark{name, at})
	}
	slices.SortFunc(marks, func(a, b mark) int { return a.at.Compare(b.at) })
	own := make(map[string]time.Duration, len(marks))
	for i, m := range marks {
		end := now
		if i+1 < len(marks) {
			end = marks[i+1].at
		}
		own[m.name] = end.Sub(m.at)
	}
	return own
}

// Unwrap lets net/http find the underlying writer for Flush and Hijack. Without it, wrapping the
// writer would turn every streaming response into a buffered one.
func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }
