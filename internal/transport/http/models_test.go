package http

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/frappe/pathway/internal/config"
	"github.com/frappe/pathway/internal/domain"
	"github.com/frappe/pathway/internal/observability"
	"github.com/frappe/pathway/internal/service/admission"
	"github.com/frappe/pathway/internal/service/catalog"
	"github.com/frappe/pathway/internal/service/metering"
	"github.com/frappe/pathway/internal/service/provisioning"
	"github.com/frappe/pathway/internal/service/routing"
	"github.com/frappe/pathway/internal/service/transform"
	"github.com/frappe/pathway/internal/transport/http/middleware"
	"github.com/frappe/pathway/internal/transport/http/proxy"
)

// accessFixture rebuilds the fixture's handler with the access log going to a buffer, so a test
// can assert on the lines the server writes.
func accessFixture(t *testing.T, f *fixture) *bytes.Buffer {
	t.Helper()
	access := &bytes.Buffer{}
	logs := observability.Discard()
	repos := f.store.Repositories()
	transforms, err := transform.NewChain(transform.Default)
	if err != nil {
		t.Fatalf("transform chain: %v", err)
	}
	server := New(config.Config{AdminToken: "admin-token"}, Services{
		Admission:    admission.New(repos.Keys, repos.Groups, repos.Limits),
		Routing:      routing.New(repos, logs.Process, routing.Options{}),
		Metering:     metering.New(repos.Usage, repos.Limits, repos.Health, logs.Process),
		Catalog:      catalog.New(repos.Routes),
		Provisioning: provisioning.New(repos, logs.Process),
		Transform:    transforms,
		Proxy:        proxy.New(proxy.Options{}, logs.Process),
		Access:       slog.New(slog.NewJSONHandler(access, nil)),
		MaxBodyBytes: func() int64 { return 0 },
	}, logs.Process)
	handler, err := server.DataHandler(middleware.GatewayChain)
	if err != nil {
		t.Fatalf("DataHandler: %v", err)
	}
	f.handler = handler
	return access
}

func accessLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var lines []map[string]any
	for _, raw := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if raw == "" {
			continue
		}
		var line map[string]any
		if err := json.Unmarshal([]byte(raw), &line); err != nil {
			t.Fatalf("unparseable access line %q: %v", raw, err)
		}
		lines = append(lines, line)
	}
	return lines
}

// The model list is answered outside the data chain, which is exactly how it could vanish from
// the access log — this pins that it does not, and that the line names the caller's key.
func TestListingModelsLeavesAnAccessLine(t *testing.T) {
	f := newFixture(t, jsonEngine(`{}`))
	access := accessFixture(t, f)

	r := httptest.NewRequest(http.MethodGet, "/openai/v1/models", nil)
	r.Header.Set("Authorization", "Bearer "+secret)
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body)
	}

	lines := accessLines(t, access)
	if len(lines) != 1 {
		t.Fatalf("got %d access lines, want exactly 1: %v", len(lines), lines)
	}
	line := lines[0]
	if line["path"] != "/openai/v1/models" || line["status"] != float64(200) {
		t.Errorf("access line = %v", line)
	}
	if line["key"] != "abc123" {
		t.Errorf("key = %v — the handler authenticates inline, so it must attribute the line itself", line["key"])
	}
}

// No key is a 401, as on the inference path: a list answered anyway hides a client that forgot its key.
func TestListingModelsWithoutAKeyIsRefused(t *testing.T) {
	f := newFixture(t, jsonEngine(`{}`))

	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/openai/v1/models", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401; body = %s", w.Code, w.Body)
	}
}

// What the gateway refuses on its own endpoints leaves its reason on the access line, as a refused
// inference request does.
func TestARefusalOffTheChainLogsItsReason(t *testing.T) {
	elsewhere, err := domain.ParseAllowedIPs("203.0.113.0/24")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		path, key string
		allowed   []netip.Prefix
		status    float64
		reason    string
	}{
		{"/openai/v1/models", secret, elsewhere, 403, "this key is not allowed from 192.0.2.1"},
		{"/v1/key/balance", "sk-unknown", nil, 401, "unknown api key"},
		{"/openai/v1/messages", secret, nil, 404, "no such path under /openai; Anthropic clients use /anthropic/v1/messages"},
	} {
		t.Run(c.path, func(t *testing.T) {
			f := newFixture(t, jsonEngine(`{}`))
			f.store.Teams["test-team"] = domain.TeamRecord{AllowedIPs: c.allowed}
			access := accessFixture(t, f)

			r := httptest.NewRequest(http.MethodGet, c.path, nil)
			r.Header.Set("Authorization", "Bearer "+c.key)
			w := httptest.NewRecorder()
			f.handler.ServeHTTP(w, r)

			lines := accessLines(t, access)
			if len(lines) != 1 || lines[0]["status"] != c.status || lines[0]["reason"] != c.reason {
				t.Errorf("lines = %v, want one %v saying %q", lines, c.status, c.reason)
			}
			if !strings.Contains(w.Body.String(), c.reason) {
				t.Errorf("body = %s, want it to say %q", w.Body, c.reason)
			}
		})
	}
}

// Nothing the server answers goes unlogged — a request for a path no route claims still leaves
// its line, the way an nginx access log records every request that reached it.
func TestAnUnknownPathLeavesA404AccessLine(t *testing.T) {
	f := newFixture(t, jsonEngine(`{}`))
	access := accessFixture(t, f)

	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/nowhere", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d", w.Code)
	}

	lines := accessLines(t, access)
	if len(lines) != 1 || lines[0]["path"] != "/nowhere" || lines[0]["status"] != float64(404) {
		t.Errorf("lines = %v, want one 404 line for /nowhere", lines)
	}
}

// The listener wrap and the data chain both carry an accesslog stage; the inner one must step
// aside or every inference request would be billed two log lines.
func TestAChainedRequestLogsExactlyOnce(t *testing.T) {
	f := newFixture(t, jsonEngine(`{`+usageObject+`}`))
	access := accessFixture(t, f)

	resp := f.post("/openai/v1/chat/completions", `{"model":"qwen3-4b","messages":[]}`)
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.Code, resp.Body)
	}

	lines := accessLines(t, access)
	if len(lines) != 1 {
		t.Fatalf("got %d access lines, want exactly 1: %v", len(lines), lines)
	}
	if lines[0]["key"] != "abc123" || lines[0]["team"] != "test-team" || lines[0]["model"] != "qwen3-4b" {
		t.Errorf("line = %v — the outer accesslog must still see what the chain resolved", lines[0])
	}
}

func TestOwnedByIsTheProviderPrefix(t *testing.T) {
	for id, want := range map[string]string{
		"anthropic/claude-opus-5": "anthropic",
		"frappe/qwen3-4b":         "frappe",
		"qwen3-4b":                "frappe",
		"a/b/c":                   "a",
	} {
		if got := ownerOf(id); got != want {
			t.Errorf("ownerOf(%q) = %q, want %q", id, got, want)
		}
	}
}

// The Anthropic list's display_name is the name the model's rows carry, and the id for one with none.
func TestTheAnthropicModelListShowsTheDisplayNameItsRowsCarry(t *testing.T) {
	f := newFixture(t, jsonEngine(`{}`))
	f.store.Groups["acme"] = domain.GroupRecord{Models: domain.ModelSet("qwen3-4b,qwen3-named")}
	named := f.store.Routes["qwen3-4b"][0]
	named.DisplayName = "Qwen 3 Named"
	f.store.Routes["qwen3-named"] = []domain.Route{named}

	r := httptest.NewRequest(http.MethodGet, "/anthropic/v1/models", nil)
	r.Header.Set("Authorization", "Bearer "+secret)
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	var list struct {
		Data []struct {
			ID          string `json:"id"`
			DisplayName string `json:"display_name"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || len(list.Data) != 2 {
		t.Fatalf("list = %d %s", w.Code, w.Body)
	}
	shown := map[string]string{}
	for _, model := range list.Data {
		shown[model.ID] = model.DisplayName
	}
	if shown["qwen3-named"] != "Qwen 3 Named" || shown["qwen3-4b"] != "qwen3-4b" {
		t.Errorf("display names = %v, want the pushed name and, with none, the id", shown)
	}
}

// Both lists show the efforts a model's rows carry, and leave the key off a model that has none.
func TestModelListsShowSupportedReasoningEfforts(t *testing.T) {
	f := newFixture(t, jsonEngine(`{}`))
	f.store.Groups["acme"] = domain.GroupRecord{Models: domain.ModelSet("qwen3-4b,qwen3-think")}
	thinking := f.store.Routes["qwen3-4b"][0]
	thinking.SupportedReasoningEfforts = []string{"none", "low", "high"}
	f.store.Routes["qwen3-think"] = []domain.Route{thinking}

	for _, path := range []string{"/openai/v1/models", "/anthropic/v1/models"} {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("Authorization", "Bearer "+secret)
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		var list struct {
			Data []struct {
				ID      string    `json:"id"`
				Efforts *[]string `json:"supported_reasoning_efforts"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || len(list.Data) != 2 {
			t.Fatalf("%s = %d %s", path, w.Code, w.Body)
		}
		efforts := map[string]*[]string{}
		for _, model := range list.Data {
			efforts[model.ID] = model.Efforts
		}
		if efforts["qwen3-4b"] != nil {
			t.Errorf("%s: a model without efforts carries the key: %s", path, w.Body)
		}
		if got := efforts["qwen3-think"]; got == nil || !slices.Equal(*got, thinking.SupportedReasoningEfforts) {
			t.Errorf("%s: qwen3-think efforts = %v, want %v", path, got, thinking.SupportedReasoningEfforts)
		}
	}
}
