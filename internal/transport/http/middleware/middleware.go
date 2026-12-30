// Package middleware is the extension point. Every stage of the request path is one of these,
// registered by name and ordered by configuration, so adding behaviour is a new file plus a name in
// a list — never an edit to a handler.
package middleware

import (
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/frappe/pathway/internal/repository"
	"github.com/frappe/pathway/internal/service/admission"
	"github.com/frappe/pathway/internal/service/metering"
	"github.com/frappe/pathway/internal/service/routing"
	"github.com/frappe/pathway/internal/service/transform"
)

// Middleware is the only shape a component must satisfy — plain net/http, so anything written
// against the standard library composes without an adapter.
type Middleware func(http.Handler) http.Handler

// Deps is everything a middleware may reach. A middleware that needs something not here is asking
// for a dependency the request path does not have, which is the check this struct exists to be.
type Deps struct {
	Admission *admission.Service
	Routing   *routing.Service
	Metering  *metering.Service
	Transform *transform.Chain
	// ProviderKeys counts what each vendor credential answered. Unused on an ingress.
	ProviderKeys repository.ProviderKeys
	Drain        DrainState
	// Maintenance refuses new requests while in-flight ones finish; InFlight counts those let through.
	Maintenance func() bool
	InFlight    *atomic.Int64
	RealtimeWG  *sync.WaitGroup
	Log         *slog.Logger
	// Access is the per-request record. Separate from Log because it is a record, not a
	// diagnostic, and must not move when the log level does.
	Access *slog.Logger
	// Payload is where opted-in users' prompts and outputs go — customer content, its own file so
	// it can carry its own retention. Nil disables the payloadlog stage box-wide.
	Payload *slog.Logger

	// MaxBodyBytes bounds a request body. Beyond it the caller gets a 413 rather than the process
	// growing to hold whatever was sent. Read per request so a reload moves it.
	MaxBodyBytes func() int64
	// IngressToken is the bearer a gateway must present on an ingress. Blank on a gateway.
	IngressToken string
	// Geography is this gateway's; a user pinned elsewhere is refused.
	Geography string
}

// AccessLog is where a request's record goes: Access, or Log on a box with no file of its own for it.
func (d Deps) AccessLog() *slog.Logger {
	if d.Access == nil {
		return d.Log
	}
	return d.Access
}

// DrainState reports whether the process is shutting down. An interface so the lifecycle owns the
// flag and the middleware only reads it.
type DrainState interface {
	Draining() bool
}

// Factory builds a middleware from the shared deps. Registered at init; resolved at startup.
type Factory func(Deps) (Middleware, error)

var (
	mu       sync.RWMutex
	registry = map[string]Factory{}
)

// Register adds a middleware under its name.
func Register(name string, factory Factory) {
	mu.Lock()
	defer mu.Unlock()
	registry[name] = factory
}

// Registered is every middleware the binary knows about, sorted — for the startup log, so a
// rejected name in the configured list can be compared against what was available.
func Registered() []string {
	mu.RLock()
	defer mu.RUnlock()
	return sortedLocked()
}

// GatewayChain's order is load-bearing: recover outermost so a panic below is still answered,
// accesslog around everything it times, drain above auth so a restarting box answers the same
// whatever the key, meter directly below route because route claims a slot that must come back,
// fallback and retry below meter (one bill however many attempts) but above transform and
// upstreamauth (each attempt rewrites the body and the credential), and fallback above retry (a
// model's keys are all tried before the next model is). guardrail sits below payloadlog, which
// records what the client sent, and above route, so every attempt forwards what it left.
var GatewayChain = []string{
	"recover", "accesslog", "drain",
	"auth", "quota", "body", "modelaccess", "payloadlog", "guardrail",
	"route", "meter", "fallback", "retry", "transform", "upstreamauth",
}

// IngressChain is the same machinery with the tenant stages absent — not disabled, absent. An
// ingress holds no keys, so no stage on that box could read a key store even if one were pushed.
var IngressChain = []string{
	"recover", "accesslog", "drain",
	"ingressauth", "pick", "upstreamauth",
}

// Chain resolves names to middleware and folds them into one, in the order given. An unknown name
// is a startup error, not a warning: a misspelt `quota` would silently stop enforcing the budget.
func Chain(deps Deps, names []string) (Middleware, error) {
	mu.RLock()
	defer mu.RUnlock()

	built := make([]Middleware, 0, len(names))
	for _, name := range names {
		factory, ok := registry[name]
		if !ok {
			return nil, fmt.Errorf("unknown middleware %q; registered: %v", name, sortedLocked())
		}
		m, err := factory(deps)
		if err != nil {
			return nil, fmt.Errorf("middleware %s: %w", name, err)
		}
		built = append(built, m)
	}
	return func(next http.Handler) http.Handler {
		// Applied in reverse so the first name is the outermost wrapper, which is the order the
		// list reads in. Every stage is reached through a stamp, and so is whatever the chain
		// ends in, so the access line can say how long each held the request before handing down.
		next = entered("handler", next)
		for i := len(built) - 1; i >= 0; i-- {
			next = entered(names[i], built[i](next))
		}
		return next
	}, nil
}

// entered stamps when a stage was reached. Nothing to stamp on until accesslog has attached a
// State: From hands the stages above it a throwaway.
func entered(name string, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if state := From(r); !state.Started.IsZero() {
			if state.Entered == nil {
				state.Entered = map[string]time.Time{}
			}
			state.Entered[name] = time.Now()
		}
		h.ServeHTTP(w, r)
	})
}

func sortedLocked() []string {
	names := make([]string, 0, len(registry))
	for name := range registry {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
