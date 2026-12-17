package http

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/frappe/pathway/internal/config"
	"github.com/frappe/pathway/internal/domain"
	"github.com/frappe/pathway/internal/observability"
	"github.com/frappe/pathway/internal/repository"
	"github.com/frappe/pathway/internal/repository/memory"
	"github.com/frappe/pathway/internal/service/admission"
	"github.com/frappe/pathway/internal/service/catalog"
	"github.com/frappe/pathway/internal/service/metering"
	"github.com/frappe/pathway/internal/service/provisioning"
	"github.com/frappe/pathway/internal/service/routing"
	"github.com/frappe/pathway/internal/service/transform"
	"github.com/frappe/pathway/internal/transport/http/middleware"
	"github.com/frappe/pathway/internal/transport/http/proxy"
)

// The whole data path against a fake vLLM: what the engine received, what the client got back, and
// what landed in the store. Every one of these was untestable while nginx owned the bytes.

const (
	secret      = "gr_demo"
	usageObject = `"usage":{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120,` +
		`"prompt_tokens_details":{"cached_tokens":80}}`
)

// engineRecord is what the fake engine saw, so a test can assert on the request as forwarded.
type engineRecord struct {
	path          string
	authorization string
	requestID     string
	groveModel    string
	groveSession  string
	forwardedFor  string
	headers       http.Header
	apiKey        string
	apiVersion    string
	body          []byte
}

type fixture struct {
	t       *testing.T
	store   *memory.Store
	handler http.Handler
	engine  *httptest.Server
	seen    *engineRecord
}

// free is a pricing that charges nothing: what a route needs to be served at all
// (domain.Route.IsPriced) in a test that is not about cost.
var free = &domain.Pricing{ID: "mp-free", Counters: domain.CounterTable{{Name: "request_count", Divisor: 1}}}

func newFixture(t *testing.T, engineHandler http.HandlerFunc) *fixture {
	t.Helper()
	seen := &engineRecord{}
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		*seen = engineRecord{
			path:          r.URL.Path,
			authorization: r.Header.Get("Authorization"),
			requestID:     r.Header.Get("X-Request-Id"),
			groveModel:    r.Header.Get("X-Grove-Model"),
			groveSession:  r.Header.Get("X-Grove-Session-Key"),
			forwardedFor:  r.Header.Get("X-Forwarded-For"),
			headers:       r.Header.Clone(),
			apiKey:        r.Header.Get("x-api-key"),
			apiVersion:    r.Header.Get("anthropic-version"),
			body:          body,
		}
		engineHandler(w, r)
	}))
	t.Cleanup(engine.Close)

	store := memory.New()
	store.Keys[domain.SHA256Hex(secret)] = domain.KeyRecord{
		Status: "active", Team: "test-team", KeyPrefix: "abc123", Groups: domain.ModelSet("acme"), Budget: 1_000_000_000_000,
	}
	store.Groups["acme"] = domain.GroupRecord{Models: domain.ModelSet("qwen3-4b")}
	store.Routes["qwen3-4b"] = []domain.Route{{
		EngineURL: engine.URL + "/e/md1", InternalKey: "engine-key",
		Healthy: true, Deployment: "MD-00007", Server: "INF-1", Kind: "direct", Pricing: free,
	}}

	return &fixture{t: t, store: store, engine: engine, seen: seen, handler: buildHandler(t, store, config.Config{}, 0)}
}

// buildHandler is the data plane of newServer: the gateway chain, or the ingress chain when cfg
// names an ingress, exactly as the real server picks.
func buildHandler(t *testing.T, store *memory.Store, cfg config.Config, maxBody int64, wire ...func(*Services)) http.Handler {
	t.Helper()
	handler, err := newServer(t, store, cfg, maxBody, wire...).DataHandler(nil)
	if err != nil {
		t.Fatalf("DataHandler: %v", err)
	}
	return handler
}

// wire lets a test swap one Services field (a captured log, say) without re-stating the rest.
func newServer(t *testing.T, store *memory.Store, cfg config.Config, maxBody int64, wire ...func(*Services)) *Server {
	t.Helper()
	return newServerOver(t, store.Repositories(), cfg, maxBody, wire...)
}

// newServerOver is newServer over any store, so the same chain runs on the real one.
func newServerOver(t *testing.T, repos repository.Store, cfg config.Config, maxBody int64, wire ...func(*Services)) *Server {
	t.Helper()
	logs := observability.Discard()
	transforms, err := transform.NewChain(transform.Default)
	if err != nil {
		t.Fatalf("transform chain: %v", err)
	}
	cfg.AdminToken = "admin-token"
	services := Services{
		Admission:    admission.New(repos.Keys, repos.Groups, repos.Limits),
		Routing:      routing.New(repos, logs.Process, routing.Options{}),
		Metering:     metering.New(repos.Usage, repos.Limits, repos.Health, logs.Process),
		Catalog:      catalog.New(repos.Routes),
		Provisioning: provisioning.New(repos, logs.Process),
		ProviderKeys: repos.ProviderKeys,
		Transform:    transforms,
		Proxy:        proxy.New(proxy.Options{}, logs.Process),
		Access:       logs.Access,
		MaxBodyBytes: func() int64 { return maxBody },
	}
	for _, w := range wire {
		w(&services)
	}
	return New(cfg, services, logs.Process)
}

func (f *fixture) post(path, body string, headers ...string) *httptest.ResponseRecorder {
	f.t.Helper()
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+secret)
	r.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	return w
}

func jsonEngine(payload string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, payload)
	}
}

// A non-streaming request: forwarded whole, and its usage recorded against the key.
func TestNonStreamingRequestIsMetered(t *testing.T) {
	f := newFixture(t, jsonEngine(`{"id":"chatcmpl-1",`+usageObject+`}`))

	resp := f.post("/openai/v1/chat/completions", `{"model":"qwen3-4b","messages":[]}`)
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.Code, resp.Body)
	}
	usage := f.store.UsageOf("abc123")
	for field, want := range map[string]int64{
		"request_count": 1, "prompt_tokens": 100, "completion_tokens": 20,
		"total_tokens": 120, "cached_tokens": 80,
	} {
		if usage[field] != want {
			t.Errorf("usage[%s] = %d, want %d", field, usage[field], want)
		}
	}
}

// The engine's path is the route's base plus the path the client asked for, and the client's key
// never reaches it.
func TestTheEngineSeesTheRewrittenRequest(t *testing.T) {
	// The engine echoes the id, as vLLM does with --enable-request-id-headers: the client must
	// still see exactly one.
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Request-Id", r.Header.Get("X-Request-Id"))
		jsonEngine(`{`+usageObject+`}`)(w, r)
	})
	resp := f.post("/openai/v1/chat/completions", `{"model":"qwen3-4b"}`)

	if f.seen.path != "/e/md1/v1/chat/completions" {
		t.Errorf("engine path = %q, want /e/md1/v1/chat/completions", f.seen.path)
	}
	if f.seen.authorization != "Bearer engine-key" {
		t.Errorf("engine authorization = %q — the client's key must not reach an engine", f.seen.authorization)
	}
	if uuid.Validate(f.seen.requestID) != nil {
		t.Errorf("engine X-Request-Id = %q, want a uuid", f.seen.requestID)
	}
	if got := resp.Header().Values("X-Request-Id"); len(got) != 1 || got[0] != f.seen.requestID {
		t.Errorf("client got rid %v, engine got %q — the correlation is broken", got, f.seen.requestID)
	}
	if f.seen.forwardedFor == "" {
		t.Error("X-Forwarded-For was not set")
	}
	// A direct route reaches vLLM, which adopts X-Request-Id and nothing else of ours.
	if f.seen.groveModel != "" || f.seen.groveSession != "" {
		t.Errorf("ingress headers leaked to an engine: model=%q session=%q", f.seen.groveModel, f.seen.groveSession)
	}
}

// The transform, seen from the engine's side: a streaming request is guaranteed a usage frame,
// which is what lets metering trust the stream.
func TestTheBodyReachesTheEngineTransformed(t *testing.T) {
	f := newFixture(t, jsonEngine(`{`+usageObject+`}`))
	f.post("/openai/v1/chat/completions", `{"model":"qwen3-4b","stream":true}`)

	var body map[string]any
	if err := json.Unmarshal(f.seen.body, &body); err != nil {
		t.Fatalf("engine body: %v", err)
	}
	options, _ := body["stream_options"].(map[string]any)
	if options["include_usage"] != true || options["continuous_usage_stats"] != true {
		t.Errorf("usage not forced on the stream; body = %s", f.seen.body)
	}
}

// A non-streaming body reaches the engine as sent plus the tenant's cache_salt — including a
// `priority` the client chose. Engines run fcfs, which ignores it.
func TestANonStreamingBodyIsForwardedWithOnlyItsSalt(t *testing.T) {
	f := newFixture(t, jsonEngine(`{`+usageObject+`}`))
	f.post("/openai/v1/chat/completions", `{"model":"qwen3-4b","messages":[],"priority":-999}`)

	want := `{"cache_salt":"test-team","messages":[],"model":"qwen3-4b","priority":-999}`
	if string(f.seen.body) != want {
		t.Errorf("engine body = %s, want %s", f.seen.body, want)
	}
}

// The wiring behind the cachesalt transform: the tenant it prefixes with is the authenticated
// key's team, not anything the caller can choose.
func TestACacheSaltIsNamespacedByTheAuthenticatedTeam(t *testing.T) {
	f := newFixture(t, jsonEngine(`{`+usageObject+`}`))
	f.post("/openai/v1/chat/completions", `{"model":"qwen3-4b","cache_salt":"team-a","messages":[]}`)

	var body map[string]any
	if err := json.Unmarshal(f.seen.body, &body); err != nil {
		t.Fatalf("engine body: %v", err)
	}
	if body["cache_salt"] != "test-team:team-a" {
		t.Errorf("cache_salt = %v, want the tenant-prefixed form", body["cache_salt"])
	}

	f.post("/openai/v1/chat/completions", `{"model":"qwen3-4b","messages":[]}`)
	if err := json.Unmarshal(f.seen.body, &body); err != nil {
		t.Fatalf("engine body: %v", err)
	}
	if body["cache_salt"] != "test-team" {
		t.Errorf("cache_salt = %v, want the tenant", body["cache_salt"])
	}
}

// The wiring behind the cachekey transform: the partition a vendor keys its prompt cache on is
// the authenticated key's team, with the caller having sent nothing.
func TestAVendorCacheKeyIsTheAuthenticatedTeam(t *testing.T) {
	for vendor, field := range map[string]string{"openai": "prompt_cache_key", "deepseek": "user_id"} {
		f := newFixture(t, jsonEngine(`{`+usageObject+`}`))
		f.store.Groups["acme"] = domain.GroupRecord{Models: domain.ModelSet(vendor + "/chat")}
		f.store.Routes[vendor+"/chat"] = []domain.Route{{
			EngineURL: f.engine.URL, InternalKey: "vendor-key", Healthy: true,
			Vendor: vendor, Kind: "provider", Dialect: "openai", UpstreamModel: "chat", Pricing: free,
		}}
		f.post("/openai/v1/chat/completions", `{"model":"`+vendor+`/chat","messages":[]}`)

		var body map[string]any
		if err := json.Unmarshal(f.seen.body, &body); err != nil {
			t.Fatalf("%s: upstream body: %v", vendor, err)
		}
		if body[field] != "test-team" {
			t.Errorf("%s: %s = %v, want the tenant", vendor, field, body[field])
		}
	}
}

// An endpoint outside the transforms' gate must be forwarded byte-for-byte: a field one vLLM schema
// accepts, another rejects.
func TestAnUngatedEndpointIsForwardedUntouched(t *testing.T) {
	f := newFixture(t, jsonEngine(`{`+usageObject+`}`))
	const body = `{"model":"qwen3-4b","input":"hello"}`
	f.post("/openai/v1/embeddings", body)

	if string(f.seen.body) != body {
		t.Errorf("engine body = %s, want it untouched (%s)", f.seen.body, body)
	}
}

// The property the usage tee exists to preserve: the stream reaches the client unmodified, in the
// chunks the engine wrote them, and the usage frame is still captured.
func TestAStreamIsRelayedUnmodifiedAndStillMetered(t *testing.T) {
	frames := []string{
		`data: {"choices":[{"delta":{"content":"He"}}]}`,
		`data: {"choices":[{"delta":{"content":"llo"}}]}`,
		`data: {"choices":[],` + usageObject + `}`,
		`data: [DONE]`,
	}
	f := newFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, frame := range frames {
			_, _ = io.WriteString(w, frame+"\n\n")
			w.(http.Flusher).Flush()
		}
	})

	resp := f.post("/openai/v1/chat/completions", `{"model":"qwen3-4b","stream":true}`)
	want := strings.Join(frames, "\n\n") + "\n\n"
	if resp.Body.String() != want {
		t.Errorf("stream was altered.\n got: %q\nwant: %q", resp.Body.String(), want)
	}
	if got := f.store.UsageOf("abc123")["total_tokens"]; got != 120 {
		t.Errorf("total_tokens = %d, want 120 — the usage frame was not captured", got)
	}
}

// A stream split across arbitrary read boundaries must still yield the usage line — the carry
// across chunks is the whole reason the tee is not a simple per-read scan.
func TestAUsageFrameSplitAcrossWritesIsStillCaptured(t *testing.T) {
	payload := `data: {"choices":[],` + usageObject + "}\n\n"
	f := newFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i := 0; i < len(payload); i += 7 { // deliberately not a frame boundary
			end := min(i+7, len(payload))
			_, _ = io.WriteString(w, payload[i:end])
			w.(http.Flusher).Flush()
		}
	})
	f.post("/openai/v1/chat/completions", `{"model":"qwen3-4b","stream":true}`)

	if got := f.store.UsageOf("abc123")["total_tokens"]; got != 120 {
		t.Errorf("total_tokens = %d, want 120", got)
	}
}

// firstByte is a client that says when the first byte of the answer reached it: the upstream's
// 200 is on record by then, so a client that leaves after it abandons a served request.
type firstByte struct {
	*httptest.ResponseRecorder
	once sync.Once
	got  chan struct{}
}

func (c *firstByte) Write(b []byte) (int, error) {
	c.once.Do(func() { close(c.got) })
	return c.ResponseRecorder.Write(b)
}

// The case a metering call placed after the proxy would miss, and the one that leaves an engine
// counted as busy forever. The upstream served the request, so it is still a request.
func TestAClientDisconnectStillReleasesTheSlot(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[]}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done() // hold the stream open until the client goes away
	})

	ctx, cancel := context.WithCancel(context.Background())
	r := httptest.NewRequest(http.MethodPost, "/openai/v1/chat/completions",
		strings.NewReader(`{"model":"qwen3-4b","stream":true}`)).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer "+secret)

	client := &firstByte{ResponseRecorder: httptest.NewRecorder(), got: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.handler.ServeHTTP(client, r)
	}()

	<-client.got
	cancel()
	<-done

	engineURL := f.store.Routes["qwen3-4b"][0].EngineURL
	if got := len(f.store.InFlight[engineURL]); got != 0 {
		t.Errorf("in-flight = %d after a disconnect — the engine stays out of rotation", got)
	}
	if f.store.UsageOf("abc123")["request_count"] != 1 {
		t.Error("an abandoned request was not counted at all")
	}
}

// A dead engine is counted against it, so three in a row take it out of rotation.
func TestADeadUpstreamIsA502AndCountsAgainstTheTarget(t *testing.T) {
	f := newFixture(t, jsonEngine(`{}`))
	f.engine.Close() // the route now points at nothing

	resp := f.post("/openai/v1/chat/completions", `{"model":"qwen3-4b"}`)
	if resp.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", resp.Code)
	}
	engineURL := f.store.Routes["qwen3-4b"][0].EngineURL
	if f.store.Failures[engineURL] != 1 {
		t.Errorf("failures = %d, want 1", f.store.Failures[engineURL])
	}
	if len(f.store.InFlight[engineURL]) != 0 {
		t.Error("a failed hop left its in-flight slot claimed")
	}
}

// An ingress hop is a hand-off: it reads no body, so the model goes as a header — and the session
// with it, hashed, because it is the tier that must not learn whose request this is.
func TestAnIngressRouteGetsHeadersAndAHashedSession(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Grove-Engine", "MD-00099")
		_, _ = io.WriteString(w, `{`+usageObject+`}`)
	})
	f.store.Routes["qwen3-4b"][0].Kind = "ingress"

	f.post("/openai/v1/chat/completions", `{"model":"qwen3-4b","user":"acme-support-bot"}`)

	if f.seen.groveModel != "qwen3-4b" {
		t.Errorf("X-Grove-Model = %q", f.seen.groveModel)
	}
	if f.seen.groveSession != domain.SHA256Hex("acme-support-bot") {
		t.Errorf("X-Grove-Session-Key = %q, want the hash", f.seen.groveSession)
	}
	if strings.Contains(f.seen.groveSession, "acme") {
		t.Error("the caller's own session string reached the infra plane")
	}
}

func TestDataPathRefusals(t *testing.T) {
	for _, c := range []struct {
		name, body, key string
		want            int
	}{
		{"a model the key may not use", `{"model":"secret-model"}`, secret, http.StatusForbidden},
		// Granted, but every placement is gone. A different answer from the 403 above on purpose:
		// 503 says the model is down, 403 says it was never yours.
		{"a granted model with no placement", `{"model":"drained"}`, secret, http.StatusServiceUnavailable},
		{"an unknown key", `{"model":"qwen3-4b"}`, "nope", http.StatusUnauthorized},
		// A body with no model to read has nowhere to go, and says so: not the grant check's 403.
		{"a body that names no model", `{"messages":[]}`, secret, http.StatusBadRequest},
		{"an empty body", ``, secret, http.StatusBadRequest},
		{"a body that is not JSON", `this is not json`, secret, http.StatusBadRequest},
		{"a body that is JSON but no object", `["qwen3-4b"]`, secret, http.StatusBadRequest},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, jsonEngine(`{}`))
			f.store.Groups["acme"] = domain.GroupRecord{Models: domain.ModelSet("qwen3-4b,drained")}
			r := httptest.NewRequest(http.MethodPost, "/openai/v1/chat/completions", strings.NewReader(c.body))
			r.Header.Set("Authorization", "Bearer "+c.key)
			w := httptest.NewRecorder()
			f.handler.ServeHTTP(w, r)

			if w.Code != c.want {
				t.Fatalf("status = %d, want %d (%s)", w.Code, c.want, w.Body)
			}
			// Every refusal is OpenAI-shaped, so a client parses it the same way whichever gate
			// produced it.
			var body struct {
				Error struct{ Message, Type string } `json:"error"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Error.Message == "" {
				t.Errorf("refusal body is not OpenAI-shaped: %s", w.Body)
			}
			if f.seen.path != "" {
				t.Error("a refused request still reached the engine")
			}
		})
	}
}

// A refused request must never claim a slot it will not release.
func TestARefusedRequestClaimsNothing(t *testing.T) {
	f := newFixture(t, jsonEngine(`{}`))
	f.post("/openai/v1/chat/completions", `{"model":"secret-model"}`)

	for engine, ids := range f.store.InFlight {
		if len(ids) != 0 {
			t.Errorf("%s holds %d slots after a refusal", engine, len(ids))
		}
	}
}

// A user pinned to a geography is served only by that geography's gateways, on inference and on
// the model list alike. A gateway with no geography refuses every pin.
func TestAGeographyPinIsHonoured(t *testing.T) {
	for _, c := range []struct {
		name, gateway, pin string
		want               int
	}{
		{"unpinned", "in", "", http.StatusOK},
		{"pinned here", "eu", "eu", http.StatusOK},
		{"pinned elsewhere", "in", "eu", http.StatusForbidden},
		{"gateway without a geography", "", "eu", http.StatusForbidden},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, jsonEngine(`{}`))
			f.withKey(func(k *domain.KeyRecord) { k.Geography = c.pin })
			f.handler = buildHandler(t, f.store, config.Config{Geography: c.gateway}, 0)

			w := f.post("/openai/v1/chat/completions", `{"model":"qwen3-4b"}`)
			if w.Code != c.want {
				t.Fatalf("inference status = %d, want %d (%s)", w.Code, c.want, w.Body)
			}
			if c.want == http.StatusForbidden && !strings.Contains(w.Body.String(), "restricted to geography eu") {
				t.Errorf("refusal does not name the pin: %s", w.Body)
			}

			r := httptest.NewRequest(http.MethodGet, "/openai/v1/models", nil)
			r.Header.Set("Authorization", "Bearer "+secret)
			listing := httptest.NewRecorder()
			f.handler.ServeHTTP(listing, r)
			if listing.Code != c.want {
				t.Errorf("/openai/v1/models status = %d, want %d (%s)", listing.Code, c.want, listing.Body)
			}
		})
	}
}

// A team's allowed addresses gate inference and the gateway's own answers alike, ahead of the cap,
// on the peer's address: a forwarding header moves nothing.
func TestATeamsAllowedIPsAreHonoured(t *testing.T) {
	for _, c := range []struct {
		name, allowed string
		want          int
	}{
		{"no list", "", http.StatusOK},
		{"inside", "192.0.2.0/24", http.StatusOK}, // httptest's peer is 192.0.2.1
		{"outside", "203.0.113.0/24", http.StatusForbidden},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, jsonEngine(`{}`))
			allowed, err := domain.ParseAllowedIPs(c.allowed)
			if err != nil {
				t.Fatal(err)
			}
			f.store.Teams["test-team"] = domain.TeamRecord{AllowedIPs: allowed}
			if c.want == http.StatusForbidden {
				f.withKey(func(k *domain.KeyRecord) { k.Budget = 0 })
			}

			w := f.post("/openai/v1/chat/completions", `{"model":"qwen3-4b"}`, "X-Forwarded-For", "203.0.113.7")
			if w.Code != c.want {
				t.Fatalf("inference status = %d, want %d (%s)", w.Code, c.want, w.Body)
			}
			if c.want == http.StatusForbidden && !strings.Contains(w.Body.String(), "not allowed from 192.0.2.1") {
				t.Errorf("refusal does not name the address: %s", w.Body)
			}

			for _, path := range []string{"/openai/v1/models", "/v1/key/balance"} {
				r := httptest.NewRequest(http.MethodGet, path, nil)
				r.Header.Set("Authorization", "Bearer "+secret)
				answer := httptest.NewRecorder()
				f.handler.ServeHTTP(answer, r)
				if answer.Code != c.want {
					t.Errorf("%s status = %d, want %d (%s)", path, answer.Code, c.want, answer.Body)
				}
			}
		})
	}
}

// The body cap: beyond it the caller gets a 413 rather than the process growing to hold whatever
// was sent.
func TestAnOversizedBodyIsRefused(t *testing.T) {
	store := memory.New()
	store.Keys[domain.SHA256Hex(secret)] = domain.KeyRecord{Status: "active", Team: "test-team", KeyPrefix: "abc123", Groups: domain.ModelSet("acme"), Budget: 1_000_000_000_000}
	store.Groups["acme"] = domain.GroupRecord{Models: domain.ModelSet("qwen3-4b")}
	handler := buildHandler(t, store, config.Config{}, 128)

	r := httptest.NewRequest(http.MethodPost, "/openai/v1/chat/completions",
		strings.NewReader(fmt.Sprintf(`{"model":"qwen3-4b","x":%q}`, strings.Repeat("a", 4096))))
	r.Header.Set("Authorization", "Bearer "+secret)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)

	if w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d, want 413", w.Code)
	}
}

// /v1/models is answered here and never forwarded — an engine only knows its own model.
func TestModelsIsAnsweredByTheGateway(t *testing.T) {
	f := newFixture(t, jsonEngine(`{}`))
	r := httptest.NewRequest(http.MethodGet, "/openai/v1/models", nil)
	r.Header.Set("Authorization", "Bearer "+secret)
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	if f.seen.path != "" {
		t.Error("/openai/v1/models was forwarded to an engine")
	}
	var list struct {
		Data []struct{ ID string } `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Data) != 1 || list.Data[0].ID != "qwen3-4b" {
		t.Errorf("models = %v, want just the entitled one", list.Data)
	}
}

// A model whose pricing has not reached this gateway is neither served nor listed: served, it
// would be free.
func TestAnUnpricedModelIsNeitherServedNorListed(t *testing.T) {
	f := newFixture(t, jsonEngine(`{}`))
	f.store.Routes["qwen3-4b"][0].Pricing = nil

	resp := f.post("/openai/v1/chat/completions", `{"model":"qwen3-4b","messages":[]}`)
	if resp.Code != http.StatusServiceUnavailable || f.seen.path != "" {
		t.Errorf("status = %d, engine saw %q; want a 503 and no dial", resp.Code, f.seen.path)
	}

	r := httptest.NewRequest(http.MethodGet, "/openai/v1/models", nil)
	r.Header.Set("Authorization", "Bearer "+secret)
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "qwen3-4b") {
		t.Errorf("model list = %d %s, want it without the unpriced model", w.Code, w.Body)
	}
}

// While draining, a NEW request gets a real message with a retry hint rather than a reset.
func TestDrainingAnswersARestartingMessage(t *testing.T) {
	f := newFixture(t, jsonEngine(`{}`))
	f.handler = drainingHandler(t, f.store)

	resp := f.post("/openai/v1/chat/completions", `{"model":"qwen3-4b"}`)
	if resp.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", resp.Code)
	}
	if resp.Header().Get("Retry-After") == "" {
		t.Error("no Retry-After — a client has nothing to back off on")
	}
	if !strings.Contains(resp.Body.String(), "restarting") {
		t.Errorf("body = %s, want a restarting message", resp.Body)
	}
	if f.seen.path != "" {
		t.Error("a request was forwarded while draining")
	}
}

type alwaysDraining struct{}

func (alwaysDraining) Draining() bool { return true }

func drainingHandler(t *testing.T, store *memory.Store) http.Handler {
	t.Helper()
	logs := observability.Discard()
	repos := store.Repositories()
	transforms, _ := transform.NewChain(transform.Default)
	server := New(config.Config{AdminToken: "admin-token"}, Services{
		Admission:    admission.New(repos.Keys, repos.Groups, repos.Limits),
		Routing:      routing.New(repos, logs.Process, routing.Options{}),
		Metering:     metering.New(repos.Usage, repos.Limits, repos.Health, logs.Process),
		Catalog:      catalog.New(repos.Routes),
		Provisioning: provisioning.New(repos, logs.Process),
		ProviderKeys: repos.ProviderKeys,
		Transform:    transforms,
		Proxy:        proxy.New(proxy.Options{}, logs.Process),
		Drain:        alwaysDraining{},
		Access:       logs.Access,
	}, logs.Process)
	handler, err := server.DataHandler(middleware.GatewayChain)
	if err != nil {
		t.Fatalf("DataHandler: %v", err)
	}
	return handler
}

// A chain naming a stage that does not exist must stop the process. A misspelt `quota` that merely
// warned would silently stop enforcing the budget.
func TestAnUnknownMiddlewareRefusesToStart(t *testing.T) {
	store := memory.New()
	logs := observability.Discard()
	repos := store.Repositories()
	server := New(config.Config{AdminToken: "t"}, Services{
		Admission: admission.New(repos.Keys, repos.Groups, repos.Limits),
		Routing:   routing.New(repos, logs.Process, routing.Options{}),
		Metering:  metering.New(repos.Usage, repos.Limits, repos.Health, logs.Process),
		Proxy:     proxy.New(proxy.Options{}, logs.Process),
	}, logs.Process)

	if _, err := server.DataHandler([]string{"recover", "quotaa"}); err == nil {
		t.Fatal("a misspelt middleware name was accepted")
	}
}

// Timing guard for the streaming property: a client must see the first token long before the
// engine finishes, or the response is being buffered somewhere.
func TestTokensArriveBeforeTheResponseEnds(t *testing.T) {
	firstSeen := make(chan time.Time, 1)
	f := newFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		w.(http.Flusher).Flush()
		firstSeen <- time.Now()
		time.Sleep(150 * time.Millisecond)
		_, _ = io.WriteString(w, "data: {"+usageObject+"}\n\n")
	})

	start := time.Now()
	resp := f.post("/openai/v1/chat/completions", `{"model":"qwen3-4b","stream":true}`)
	total := time.Since(start)
	flushed := <-firstSeen

	if total < 150*time.Millisecond {
		t.Fatalf("the engine's own delay did not happen; test is not measuring anything (%v)", total)
	}
	if flushed.Sub(start) > 100*time.Millisecond {
		t.Errorf("first token took %v to leave the engine — the request was held up", flushed.Sub(start))
	}
	if !strings.Contains(resp.Body.String(), "hi") {
		t.Error("the first token never reached the client")
	}
}
