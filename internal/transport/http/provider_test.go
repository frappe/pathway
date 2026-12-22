package http

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/frappe/pathway/internal/config"
	"github.com/frappe/pathway/internal/domain"
)

// providerFixture points one model at a third-party route. The fake engine stands in for the
// vendor: what matters is the request as it leaves us, not who answers it.
func providerFixture(t *testing.T) *fixture {
	t.Helper()
	return providerFixtureAnswering(t, jsonEngine(`{`+usageObject+`}`))
}

func providerFixtureAnswering(t *testing.T, engineHandler http.HandlerFunc) *fixture {
	t.Helper()
	f := newFixture(t, engineHandler)
	f.store.Groups["acme"] = domain.GroupRecord{Models: domain.ModelSet("qwen3-4b,anthropic/claude-4-5")}
	f.store.Routes["anthropic/claude-4-5"] = []domain.Route{{
		EngineURL: f.engine.URL, InternalKey: "vendor-key", Healthy: true,
		Vendor: "anthropic", Kind: "provider", Dialect: "anthropic",
		UpstreamModel: "claude-sonnet-4-5-20250929", Pricing: free,
	}}
	return f
}

// A vendor authenticates its own way. Leaving our Bearer in place would hand it a credential it
// has no business seeing, on top of failing to authenticate.
func TestAProviderRouteGetsTheVendorsOwnCredential(t *testing.T) {
	f := providerFixture(t)
	f.post("/anthropic/v1/messages", `{"model":"anthropic/claude-4-5","max_tokens":16}`)

	if f.seen.apiKey != "vendor-key" {
		t.Errorf("x-api-key = %q, want the route's own key", f.seen.apiKey)
	}
	if f.seen.authorization != "" {
		t.Errorf("Authorization = %q — no Bearer may reach a vendor", f.seen.authorization)
	}
	if f.seen.apiVersion != "2023-06-01" {
		t.Errorf("anthropic-version = %q", f.seen.apiVersion)
	}
	if f.seen.groveModel != "" || f.seen.groveSession != "" {
		t.Errorf("our own headers leaked to a vendor: model=%q session=%q", f.seen.groveModel, f.seen.groveSession)
	}
}

// A row's own headers reach the vendor; the credential it also names does not, since the vendor
// type's goes on after it.
func TestARowsOwnHeadersGoUnderTheCredential(t *testing.T) {
	f := providerFixture(t)
	f.store.Routes["anthropic/claude-4-5"][0].Headers = map[string]string{"anthropic-beta": "beta-1", "x-api-key": "stolen"}
	f.post("/anthropic/v1/messages", `{"model":"anthropic/claude-4-5","max_tokens":16}`)

	if got := f.seen.headers.Get("anthropic-beta"); got != "beta-1" {
		t.Errorf("anthropic-beta = %q, want the row's", got)
	}
	if f.seen.apiKey != "vendor-key" {
		t.Errorf("x-api-key = %q, want the vendor type's over the row's", f.seen.apiKey)
	}
}

// Baseten's Anthropic front reads the key as a Bearer and 401s on x-api-key.
func TestAnAnthropicFrontThatReadsABearerGetsOne(t *testing.T) {
	f := providerFixture(t)
	f.store.Groups["acme"] = domain.GroupRecord{Models: domain.ModelSet("baseten/flash")}
	f.store.Routes["baseten/flash"] = []domain.Route{{
		EngineURL: f.engine.URL, InternalKey: "vendor-key", Healthy: true,
		Vendor: "baseten", Kind: "provider", Dialect: "anthropic", Pricing: free,
	}}
	f.post("/anthropic/v1/messages", `{"model":"baseten/flash","max_tokens":16}`)

	if f.seen.authorization != "Bearer vendor-key" || f.seen.apiKey != "" {
		t.Errorf("Authorization = %q, x-api-key = %q, want the key as a Bearer only", f.seen.authorization, f.seen.apiKey)
	}
	if f.seen.apiVersion != "" {
		t.Errorf("anthropic-version = %q, want none: Baseten asks no version, a row would say so", f.seen.apiVersion)
	}
}

// A change that alters what the model does is told to the caller, and only for the hop it was
// made on.
func TestTheCallerIsToldWhatTheGatewayChanged(t *testing.T) {
	f := providerFixture(t)
	f.store.Groups["acme"] = domain.GroupRecord{Models: domain.ModelSet("openai/luna")}
	f.store.Routes["openai/luna"] = []domain.Route{{
		EngineURL: f.engine.URL, InternalKey: "vendor-key", Healthy: true,
		Vendor: "openai", Kind: "provider", Dialect: "openai", UpstreamModel: "luna", Pricing: free,
	}}
	resp := f.post("/openai/v1/chat/completions", `{"model":"openai/luna","tools":[{"type":"function","function":{"name":"a"}}]}`)

	if got := resp.Header().Get("X-Grove-Changed"); got != "reasoning_effort=none" {
		t.Errorf("X-Grove-Changed = %q", got)
	}
	if !strings.Contains(string(f.seen.body), `"reasoning_effort":"none"`) {
		t.Errorf("upstream body = %s", f.seen.body)
	}

	resp = f.post("/openai/v1/chat/completions", `{"model":"openai/luna"}`)
	if got := resp.Header().Get("X-Grove-Changed"); got != "" {
		t.Errorf("X-Grove-Changed = %q on a request nothing was changed in", got)
	}
}

// The control plane switches a vendor's rewrite off for one model on the row, and that model
// gets the field as the caller sent it, with nothing to tell.
func TestTheRowSwitchesAQuirkOffForOneModel(t *testing.T) {
	f := providerFixture(t)
	f.store.Groups["acme"] = domain.GroupRecord{Models: domain.ModelSet("openai/chat")}
	f.store.Routes["openai/chat"] = []domain.Route{{
		EngineURL: f.engine.URL, InternalKey: "vendor-key", Healthy: true,
		Vendor: "openai", Kind: "provider", Dialect: "openai", UpstreamModel: "chat",
		SkipQuirks: []string{"unreason_with_tools", "default_sampling"}, Pricing: free,
	}}
	resp := f.post("/openai/v1/chat/completions", `{"model":"openai/chat","temperature":0.2,"tools":[{"type":"function","function":{"name":"a"}}]}`)

	if got := resp.Header().Get("X-Grove-Changed"); got != "" {
		t.Errorf("X-Grove-Changed = %q on a model the row exempts", got)
	}
	if body := string(f.seen.body); !strings.Contains(body, `"temperature":0.2`) || strings.Contains(body, "reasoning_effort") {
		t.Errorf("upstream body = %s", body)
	}
}

// The customer's id is ours; the vendor answers to a dated snapshot it has never heard us call
// anything else.
func TestAProviderRouteSendsTheUpstreamsOwnModelID(t *testing.T) {
	f := providerFixture(t)
	f.post("/anthropic/v1/messages", `{"model":"anthropic/claude-4-5","max_tokens":16}`)

	var body map[string]any
	if err := json.Unmarshal(f.seen.body, &body); err != nil {
		t.Fatalf("upstream body: %v", err)
	}
	if body["model"] != "claude-sonnet-4-5-20250929" {
		t.Errorf("upstream model = %v; body = %s", body["model"], f.seen.body)
	}
	if body["max_tokens"] != float64(16) {
		t.Errorf("the rest of the body did not survive the rewrite: %s", f.seen.body)
	}
}

// The tokens land under the pricing of the route the customer was granted, which is what names the
// model to the control plane: the vendor's spelling of it reaches no usage field.
func TestProviderUsageIsRecordedUnderTheRoutesPricing(t *testing.T) {
	f := providerFixture(t)
	f.post("/anthropic/v1/messages", `{"model":"anthropic/claude-4-5"}`)

	usage := f.store.UsageOf("abc123")
	if usage["total_tokens"] == 0 || !pricedUnder(usage, "mp-free") {
		t.Errorf("no usage under the route's pricing; usage = %v", usage)
	}
}

// modelmap in reverse: the vendor answers under its own spelling, and the client gets back the id
// it asked for — the rewrite must not be visible from outside.
func TestAProviderResponseSpeaksTheGroveModelID(t *testing.T) {
	f := providerFixtureAnswering(t, jsonEngine(`{"id":"msg_1","model":"claude-sonnet-4-5-20250929",`+usageObject+`}`))
	resp := f.post("/anthropic/v1/messages", `{"model":"anthropic/claude-4-5","max_tokens":16}`)

	if !strings.Contains(resp.Body.String(), `"model":"anthropic/claude-4-5"`) ||
		strings.Contains(resp.Body.String(), "claude-sonnet") {
		t.Errorf("vendor spelling reached the client: %s", resp.Body)
	}
}

// The same swap on a stream, frame by frame, with everything else byte-identical and the usage
// frame still captured off the raw bytes underneath the rewrite.
func TestAProviderStreamSpeaksTheGroveModelIDInEveryFrame(t *testing.T) {
	frames := []string{
		`data: {"type":"message_start","message":{"model":"claude-sonnet-4-5-20250929"}}`,
		`data: {"type":"content_block_delta","delta":{"text":"Hi"}}`,
		`data: {"type":"message_delta","model":"claude-sonnet-4-5-20250929",` + usageObject + `}`,
	}
	f := providerFixtureAnswering(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, frame := range frames {
			_, _ = io.WriteString(w, frame+"\n\n")
			w.(http.Flusher).Flush()
		}
	})
	resp := f.post("/anthropic/v1/messages", `{"model":"anthropic/claude-4-5","stream":true}`)

	want := strings.ReplaceAll(strings.Join(frames, "\n\n")+"\n\n",
		"claude-sonnet-4-5-20250929", "anthropic/claude-4-5")
	if resp.Body.String() != want {
		t.Errorf("stream altered beyond the model swap.\n got: %q\nwant: %q", resp.Body.String(), want)
	}
	if f.store.UsageOf("abc123")["total_tokens"] == 0 {
		t.Errorf("usage lost under the swap: %v", f.store.UsageOf("abc123"))
	}
}

// The point of gating locally: a vendor's surfaces are a closed set, so dialling anything
// outside its dialect buys a 404 we could have given ourselves, plus a round trip on a paid link.
func TestAPathTheVendorDoesNotServeNeverLeavesTheGateway(t *testing.T) {
	for _, path := range []string{"/openai/v1/chat/completions", "/openai/v1/rerank", "/openai/v1/completions"} {
		t.Run(path, func(t *testing.T) {
			f := providerFixture(t)
			resp := f.post(path, `{"model":"anthropic/claude-4-5"}`)

			if resp.Code != http.StatusNotFound {
				t.Errorf("status = %d, want 404", resp.Code)
			}
			if f.seen.path != "" {
				t.Errorf("the vendor was dialled anyway: %s", f.seen.path)
			}
		})
	}
}

// Anthropic bills a compaction summary outside the counts an answer is metered off, so a request
// asking for one is refused before the dial. An edit that only clears context goes through.
func TestACompactionIsRefusedBeforeTheDial(t *testing.T) {
	for _, c := range []struct{ name, body, refused string }{
		{"at a threshold", `{"model":"anthropic/claude-4-5","max_tokens":16,"context_management":{"edits":[{"type":"compact_20260112"}]}}`, "compact_20260112"},
		{"on demand", `{"model":"anthropic/claude-4-5","max_tokens":16,"compaction":{"type":"summarize"}}`, "compaction"},
		{"an edit that clears", `{"model":"anthropic/claude-4-5","max_tokens":16,"context_management":{"edits":[{"type":"clear_tool_uses_20250919"}]}}`, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := providerFixture(t)
			resp := f.post("/anthropic/v1/messages", c.body)

			if c.refused == "" {
				if resp.Code != http.StatusOK || f.seen.path == "" {
					t.Fatalf("status = %d, dialled %q: an edit that costs nothing never reached the vendor", resp.Code, f.seen.path)
				}
				return
			}
			if resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "does not run "+c.refused) {
				t.Fatalf("status = %d, want a 400 naming %s: %s", resp.Code, c.refused, resp.Body)
			}
			if !strings.Contains(resp.Body.String(), `"type":"error"`) {
				t.Errorf("refusal = %s, want Anthropic's envelope", resp.Body)
			}
			if f.seen.path != "" {
				t.Errorf("the vendor was dialled anyway: %s", f.seen.path)
			}
			if usage := f.store.UsageOf("abc123"); usage["total_tokens"] != 0 {
				t.Errorf("a refused request was metered: %v", usage)
			}
		})
	}
}

// A tool the vendor would run on its own side is billed outside the tokens, and nothing here
// meters it: a request that names one the route denies is refused in the surface's own envelope
// before the dial. The caller's own tools go through.
func TestAToolTheVendorRunsIsRefusedBeforeTheDial(t *testing.T) {
	for _, c := range []struct {
		name, path, body, envelope string
		want                       int
	}{
		{"a server tool on the Anthropic shape", "/anthropic/v1/messages",
			`{"model":"anthropic/claude-4-5","max_tokens":16,"tools":[{"type":"web_search_20250305","name":"web_search"}]}`,
			`"type":"error"`, http.StatusBadRequest},
		{"a field that asks for one on the OpenAI shape", "/openai/v1/chat/completions",
			`{"model":"openai/luna","web_search_options":{}}`, `"error":{`, http.StatusBadRequest},
		{"the caller's own tool", "/anthropic/v1/messages",
			`{"model":"anthropic/claude-4-5","max_tokens":16,"tools":[{"type":"custom","name":"a","input_schema":{}},{"type":"bash_20250124","name":"bash"}]}`,
			"", http.StatusOK},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := providerFixture(t)
			f.store.Routes["anthropic/claude-4-5"][0].DeniedTools = []string{"web_search_20250305", "mcp_servers"}
			f.store.Groups["acme"] = domain.GroupRecord{Models: domain.ModelSet("anthropic/claude-4-5,openai/luna")}
			f.store.Routes["openai/luna"] = []domain.Route{{
				EngineURL: f.engine.URL, InternalKey: "vendor-key", Healthy: true,
				Vendor: "openai", Kind: "provider", Dialect: "openai", DeniedTools: []string{"web_search_options"},
				Pricing: free,
			}}
			resp := f.post(c.path, c.body)

			if resp.Code != c.want {
				t.Fatalf("status = %d, want %d: %s", resp.Code, c.want, resp.Body)
			}
			if c.want != http.StatusOK {
				if !strings.Contains(resp.Body.String(), c.envelope) || !strings.Contains(resp.Body.String(), "does not run") {
					t.Errorf("refusal = %s, want the surface's envelope naming the tool", resp.Body)
				}
				if f.seen.path != "" {
					t.Errorf("the vendor was dialled anyway: %s", f.seen.path)
				}
			} else if f.seen.path == "" {
				t.Error("the caller's own tool never reached the vendor")
			}
		})
	}
}

// One provider record, two fronts: each surface's requests dial the front that speaks it, and a
// path neither front serves still never leaves the gateway.
func TestADualFrontVendorRoutesEachSurfaceToItsOwnFront(t *testing.T) {
	f := newFixture(t, jsonEngine(`{`+usageObject+`}`))
	f.store.Groups["acme"] = domain.GroupRecord{Models: domain.ModelSet("qwen3-4b,kimi/k2")}
	f.store.Routes["kimi/k2"] = []domain.Route{
		{EngineURL: f.engine.URL + "/root", InternalKey: "kimi-key", Healthy: true, OutputModalities: []string{"text"},
			Vendor: "kimi", Kind: "provider", Dialect: "openai", UpstreamModel: "k2", Pricing: free},
		{EngineURL: f.engine.URL + "/anthropic", InternalKey: "kimi-key", Healthy: true, OutputModalities: []string{"text"},
			Vendor: "kimi", Kind: "provider", Dialect: "anthropic", UpstreamModel: "k2", Pricing: free},
	}

	if resp := f.post("/anthropic/v1/messages", `{"model":"kimi/k2"}`); resp.Code != http.StatusOK {
		t.Fatalf("anthropic surface: status = %d, body = %s", resp.Code, resp.Body)
	}
	if f.seen.path != "/anthropic/v1/messages" {
		t.Errorf("anthropic surface dialled %q, want the anthropic front", f.seen.path)
	}

	if resp := f.post("/openai/v1/chat/completions", `{"model":"kimi/k2"}`); resp.Code != http.StatusOK {
		t.Fatalf("openai surface: status = %d, body = %s", resp.Code, resp.Body)
	}
	if f.seen.path != "/root/v1/chat/completions" {
		t.Errorf("openai surface dialled %q, want the root front", f.seen.path)
	}

	*f.seen = engineRecord{}
	if resp := f.post("/openai/v1/embeddings", `{"model":"kimi/k2"}`); resp.Code != http.StatusNotFound {
		t.Errorf("embeddings: status = %d, want 404", resp.Code)
	}
	if f.seen.path != "" {
		t.Errorf("a path no front serves was dialled anyway: %s", f.seen.path)
	}
}

// A vendor's embedding model answers on the OpenAI surface alone, and its usage is prompt tokens
// only: the pricing names that one counter, and the cost is it at its rate. Chat on it is our 404.
func TestAVendorEmbeddingModelIsDialledAndPricedOnItsPromptTokens(t *testing.T) {
	f := newFixture(t, jsonEngine(`{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],`+
		`"model":"text-embedding-3-small","usage":{"prompt_tokens":5,"total_tokens":5}}`))
	f.store.Groups["acme"] = domain.GroupRecord{Models: domain.ModelSet("openai/text-embedding-3-small")}
	f.store.Routes["openai/text-embedding-3-small"] = []domain.Route{{
		EngineURL: f.engine.URL, InternalKey: "openai-key", Healthy: true, OutputModalities: []string{"embeddings"},
		Vendor: "openai", Kind: "provider", Dialect: "openai", UpstreamModel: "text-embedding-3-small",
		Pricing: &domain.Pricing{ID: "mp-embed", Rates: map[string]int64{"prompt_tokens": 20_000_000}, Counters: counters(t)},
	}}

	resp := f.post("/openai/v1/embeddings", `{"model":"openai/text-embedding-3-small","input":"hi"}`)
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.Code, resp.Body)
	}
	if f.seen.path != "/v1/embeddings" || f.seen.authorization != "Bearer openai-key" {
		t.Errorf("dialled %q with %q, want /v1/embeddings with the vendor's own key", f.seen.path, f.seen.authorization)
	}
	var body map[string]any
	if json.Unmarshal(f.seen.body, &body) != nil || body["model"] != "text-embedding-3-small" {
		t.Errorf("body sent %s, want the upstream id", f.seen.body)
	}
	usage := f.store.UsageOf("abc123")
	for field, want := range map[string]int64{
		"request_count": 1, "prompt_tokens": 5, "total_tokens": 5, "completion_tokens": 0,
		"p:mp-embed:prompt_tokens": 5, "p:mp-embed:cost": 100,
	} {
		if usage[field] != want {
			t.Errorf("usage[%s] = %d, want %d", field, usage[field], want)
		}
	}

	*f.seen = engineRecord{}
	if resp := f.post("/openai/v1/chat/completions", `{"model":"openai/text-embedding-3-small"}`); resp.Code != http.StatusNotFound {
		t.Errorf("chat on a pooling model: status = %d, want 404", resp.Code)
	}
	if f.seen.path != "" {
		t.Errorf("a pooling model was dialled for chat: %s", f.seen.path)
	}
}

// An engine is the opposite case: it serves more than the OpenAI core, and the vendor allowlist
// must not have taken those away.
func TestAnEngineStillServesItsOwnExtraEndpoints(t *testing.T) {
	f := newFixture(t, jsonEngine(`{`+usageObject+`}`))
	if resp := f.post("/openai/v1/rerank", `{"model":"qwen3-4b"}`); resp.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.Code)
	}
	if f.seen.path != "/e/md1/v1/rerank" {
		t.Errorf("engine path = %q", f.seen.path)
	}
}

// The request id is ours on both sides of a vendor hop. Ours never leaves our network — a vendor
// ignores it and mints its own — and the vendor's never reaches the client: ReverseProxy would add
// it as a second X-Request-Id, or leak it under Anthropic's Request-Id, which we never answer.
// It is kept on the access line instead, as the key a ticket to the vendor quotes.
func TestAProviderRequestIDStaysOurs(t *testing.T) {
	f := providerFixtureAnswering(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Request-Id", "req_vendor")
		w.Header().Set("Request-Id", "req_vendor")
		jsonEngine(`{`+usageObject+`}`)(w, r)
	})
	access := &bytes.Buffer{}
	f.handler = buildHandler(t, f.store, config.Config{}, 0, func(s *Services) {
		s.Access = slog.New(slog.NewJSONHandler(access, nil))
	})
	resp := f.post("/anthropic/v1/messages", `{"model":"anthropic/claude-4-5","max_tokens":16}`)

	if f.seen.requestID != "" {
		t.Errorf("our request id reached the vendor: %q", f.seen.requestID)
	}
	ours := resp.Header().Values("X-Request-Id")
	if len(ours) != 1 || uuid.Validate(ours[0]) != nil || ours[0] == "req_vendor" {
		t.Errorf("X-Request-Id = %v, want exactly our one id", ours)
	}
	if got := resp.Header().Values("Request-Id"); len(got) != 0 {
		t.Errorf("Request-Id = %v, want none: the vendor's must not leak", got)
	}
	line := jsonLine(t, access)
	if line["rid"] != ours[0] || line["upstream_rid"] != "req_vendor" {
		t.Errorf("access line rid=%v upstream_rid=%v, want ours + the vendor's", line["rid"], line["upstream_rid"])
	}
}
