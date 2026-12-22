package provisioning

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/frappe/pathway/internal/domain"
	"github.com/frappe/pathway/internal/repository"
	"github.com/frappe/pathway/internal/repository/memory"
)

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func serving(model string) []domain.Route {
	return []domain.Route{{EngineURL: "https://box/e/" + model, Healthy: true}}
}

// Prune decides which models survive a complete push — the reason an ingress need not name every
// model in the catalogue every sync. Tested through the store, not by re-deriving the rule: the old
// test computed the stale set itself and compared it to itself, passing whatever the service did.
func TestPruneKeepsOnlyWhatThePayloadNames(t *testing.T) {
	for _, c := range []struct {
		name    string
		held    []string
		payload []string
		want    []string
	}{
		{"a model that moved away is dropped", []string{"a", "b", "c"}, []string{"a"}, []string{"a"}},
		{"nothing to do when the payload matches", []string{"a", "b"}, []string{"a", "b"}, []string{"a", "b"}},
		{"a payload naming more than is held drops nothing", []string{"a"}, []string{"a", "b"}, []string{"a", "b"}},
		{"an empty payload retires the whole table", []string{"a", "b"}, nil, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			store := memory.New()
			for _, model := range c.held {
				store.Routes[model] = serving(model)
			}
			payload := map[string][]domain.Route{}
			for _, model := range c.payload {
				payload[model] = serving(model)
			}

			if _, _, err := New(store.Repositories(), quiet()).ReplaceRoutes(context.Background(), payload, true); err != nil {
				t.Fatalf("ReplaceRoutes: %v", err)
			}
			assertModels(t, store, c.want)
		})
	}
}

// Without prune the payload is a partial view, so a model it does not name is left alone. This is
// what an older control plane still expects.
func TestWithoutPruneAnUnnamedModelSurvives(t *testing.T) {
	store := memory.New()
	store.Routes["a"], store.Routes["b"] = serving("a"), serving("b")

	_, pruned, err := New(store.Repositories(), quiet()).ReplaceRoutes(
		context.Background(), map[string][]domain.Route{"a": serving("a")}, false)
	if err != nil {
		t.Fatalf("ReplaceRoutes: %v", err)
	}
	if pruned != 0 {
		t.Errorf("pruned = %d, want 0", pruned)
	}
	assertModels(t, store, []string{"a", "b"})
}

// An empty list is how a model is retired explicitly, with or without prune. Its absence from the
// table is what makes a request for it 503 rather than reaching a placement that is gone.
func TestAnEmptyListRetiresThatModel(t *testing.T) {
	store := memory.New()
	store.Routes["a"], store.Routes["b"] = serving("a"), serving("b")

	if _, _, err := New(store.Repositories(), quiet()).ReplaceRoutes(
		context.Background(), map[string][]domain.Route{"a": {}}, false); err != nil {
		t.Fatalf("ReplaceRoutes: %v", err)
	}
	assertModels(t, store, []string{"b"})
}

// A key is answered again until it is acknowledged, so a control plane that failed to record it
// gets the same delta under the same id; after the ack nothing is left to pull.
func TestUsageDrainsUntilAcked(t *testing.T) {
	store := memory.New()
	store.Usage["key-1"] = map[string]int64{"total_tokens": 42}
	svc := New(store.Repositories(), quiet())
	ctx := context.Background()

	first, err := svc.DrainUsage(ctx, nil)
	if err != nil || len(first) != 1 {
		t.Fatalf("first drain = %+v, %v", first, err)
	}
	var id string
	for id = range first {
	}
	if first[id]["key-1"][""]["total_tokens"] != "42" {
		t.Fatalf("first drain = %+v", first)
	}
	if again, _ := svc.DrainUsage(ctx, nil); again[id]["key-1"][""]["total_tokens"] != "42" || len(again) != 1 {
		t.Fatalf("unacked drain = %+v, want %s again", again, id)
	}
	if n, err := svc.AckUsage(ctx, repository.Acks{id: {"key-1": {""}}}, time.Hour); err != nil || n != 1 {
		t.Fatalf("AckUsage = %d, %v", n, err)
	}
	if after, _ := svc.DrainUsage(ctx, nil); len(after) != 0 {
		t.Errorf("after ack = %+v — the same delta would be counted twice", after)
	}
}

// Drain ids sort by when they started and do not collide.
func TestDrainIDs(t *testing.T) {
	at := time.Date(2026, 9, 26, 10, 4, 5, 0, time.UTC)
	a, b := repository.NewDrainID(at), repository.NewDrainID(at)
	if a[:17] != "20260926T100405Z-" || len(a) != 25 || a == b {
		t.Errorf("ids = %q %q", a, b)
	}
}

func assertModels(t *testing.T, store *memory.Store, want []string) {
	t.Helper()
	if len(store.Routes) != len(want) {
		t.Fatalf("held %v, want %v", keysOf(store), want)
	}
	for _, model := range want {
		if _, ok := store.Routes[model]; !ok {
			t.Errorf("model %q was dropped; held %v", model, keysOf(store))
		}
	}
}

func keysOf(store *memory.Store) []string {
	out := make([]string, 0, len(store.Routes))
	for model := range store.Routes {
		out = append(out, model)
	}
	return out
}

// A vendor row naming a vendor the gateway has not met is refused before any of the push lands,
// naming the model: its quirks were never checked. Engine rows name none and are taken.
func TestAPushNamingAnUnknownVendorIsRefused(t *testing.T) {
	store := memory.New()
	row := func(name string) []domain.Route {
		return []domain.Route{{EngineURL: "https://api.example.com", Healthy: true,
			Kind: "provider", Vendor: name, Dialect: "openai"}}
	}
	service := New(store.Repositories(), quiet())

	_, _, err := service.ReplaceRoutes(context.Background(),
		map[string][]domain.Route{"morph/chat": row("morph"), "nobody/chat": row("nobody"), "blank/chat": row("")}, false)
	var denial domain.Denial
	if !errors.As(err, &denial) || denial.Status != 400 || !strings.Contains(denial.Reason, "blank/chat") {
		t.Fatalf("err = %v, want a 400 naming the first unknown model", err)
	}
	if len(store.Routes) != 0 {
		t.Errorf("a refused push landed: %v", store.Routes)
	}

	if _, _, err := service.ReplaceRoutes(context.Background(), map[string][]domain.Route{"morph/chat": row("morph")}, false); err != nil {
		t.Fatalf("a known vendor was refused: %v", err)
	}
}

// A row may say cancel, complete or nothing of a client that leaves. Anything else is refused: it
// would run as cancel while the control plane shows another word.
func TestAPushNamingAnUnknownOnClientDisconnectIsRefused(t *testing.T) {
	service := New(memory.New().Repositories(), quiet())
	for mode, refused := range map[string]bool{"": false, "cancel": false, "complete": false, "Complete": true, "drain": true} {
		_, _, err := service.ReplaceRoutes(context.Background(), map[string][]domain.Route{"anthropic/chat": {{
			EngineURL: "https://api.anthropic.com", Healthy: true, Kind: "provider", Vendor: "anthropic", Dialect: "anthropic",
			OnClientDisconnect: mode}}}, false)
		var denial domain.Denial
		if got := errors.As(err, &denial) && denial.Status == 400; got != refused || (err != nil && !refused) {
			t.Errorf("on_client_disconnect %q: err = %v, refused should be %v", mode, err, refused)
		}
	}
}

// A row that sets a body field with no name, or with no JSON value, is refused before any of the
// push lands: it would break every request to the model. A well-formed one is taken.
func TestAPushSettingAMalformedBodyFieldIsRefused(t *testing.T) {
	store := memory.New()
	service := New(store.Repositories(), quiet())
	push := func(field, value string) error {
		_, _, err := service.ReplaceRoutes(context.Background(), map[string][]domain.Route{"anthropic/chat": {{
			EngineURL: "https://api.anthropic.com", Healthy: true, Kind: "provider", Vendor: "anthropic", Dialect: "anthropic",
			Body: []domain.BodyField{{Field: field, Value: json.RawMessage(value), AddIfAbsent: true}}}}}, false)
		return err
	}
	for _, bad := range [][2]string{{"", `"us"`}, {"inference_geo", ""}, {"inference_geo", `us`}} {
		var denial domain.Denial
		if err := push(bad[0], bad[1]); !errors.As(err, &denial) || denial.Status != 400 || !strings.Contains(denial.Reason, "anthropic/chat") {
			t.Errorf("field %q value %q: err = %v, want a 400 naming the model", bad[0], bad[1], err)
		}
	}
	if len(store.Routes) != 0 {
		t.Errorf("a refused push landed: %v", store.Routes)
	}
	if err := push("inference_geo", `"us"`); err != nil {
		t.Fatalf("a well-formed body field was refused: %v", err)
	}
}

// A row that switches off a quirk the gateway does not know is refused before any of the push
// lands, naming the model, so a misspelt name cannot silently leave the rewrite on. A known one
// is taken.
func TestAPushNamingAnUnknownQuirkIsRefused(t *testing.T) {
	store := memory.New()
	row := func(quirks ...string) []domain.Route {
		return []domain.Route{{EngineURL: "https://api.openai.com", Healthy: true,
			Kind: "provider", Vendor: "openai", Dialect: "openai", SkipQuirks: quirks}}
	}
	service := New(store.Repositories(), quiet())

	_, _, err := service.ReplaceRoutes(context.Background(),
		map[string][]domain.Route{"openai/chat": row("default_sampling"), "openai/bad": row("DefaultSampling")}, false)
	var denial domain.Denial
	if !errors.As(err, &denial) || denial.Status != 400 || !strings.Contains(denial.Reason, "openai/bad") {
		t.Fatalf("err = %v, want a 400 naming the model", err)
	}
	if len(store.Routes) != 0 {
		t.Errorf("a refused push landed: %v", store.Routes)
	}

	if _, _, err := service.ReplaceRoutes(context.Background(), map[string][]domain.Route{"openai/chat": row("default_sampling")}, false); err != nil {
		t.Fatalf("a known quirk was refused: %v", err)
	}
}
