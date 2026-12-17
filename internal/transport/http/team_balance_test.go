package http

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/frappe/pathway/internal/config"
	"github.com/frappe/pathway/internal/domain"
	"github.com/frappe/pathway/internal/repository/memory"
)

const usdNano = int64(1e9)

// pooledFixture is a fixture on 16 Dec 2026 (slice 3) whose key draws on its team's 20 USD allowance.
func pooledFixture(t *testing.T, slices [4]int64) *fixture {
	f := newFixture(t, jsonEngine(`{`+usageObject+`}`))
	f.withKey(func(k *domain.KeyRecord) { k.Pooled, k.Budget = true, 0 })
	f.store.Teams["test-team"] = domain.TeamRecord{Budget: 20 * usdNano, Slices: slices}
	f.handler = buildHandler(t, f.store, config.Config{}, 0, func(s *Services) {
		s.Admission.Now = func() time.Time { return time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC) }
	})
	return f
}

func (f *fixture) get(path string) *httptest.ResponseRecorder {
	f.t.Helper()
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.Header.Set("Authorization", "Bearer "+secret)
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	return w
}

// GET /v1/team/balance is the pool: the slice as the week, and a month whose remaining leaves out
// what an idle slice lost. A slice past its cap reads 0.00 left and is still answered.
func TestTheTeamBalanceIsThePool(t *testing.T) {
	cases := []struct {
		name   string
		slices [4]int64
		want   string
	}{
		{"an idle slice is not in the month's remaining", [4]int64{5 * usdNano, 0, 21 * usdNano / 10, 0},
			`{"week":{"limit":5.00,"spent":2.10,"remaining":2.90,"resets_at":"2026-12-22T00:00:00Z"},` +
				`"month":{"limit":20.00,"spent":7.10,"remaining":7.90,"resets_at":"2027-01-01T00:00:00Z"}}`},
		{"a slice past its cap", [4]int64{0, 0, 53 * usdNano / 10, 0},
			`{"week":{"limit":5.00,"spent":5.30,"remaining":0.00,"resets_at":"2026-12-22T00:00:00Z"},` +
				`"month":{"limit":20.00,"spent":5.30,"remaining":5.00,"resets_at":"2027-01-01T00:00:00Z"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := pooledFixture(t, tc.slices)
			if w := f.get("/v1/team/balance"); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), tc.want) {
				t.Fatalf("status = %d, body = %s; want %s", w.Code, w.Body, tc.want)
			}
			if f.seen.path != "" {
				t.Error("/v1/team/balance was forwarded to an engine")
			}
		})
	}
}

// Each balance path answers one kind of key and sends the other to its own.
func TestEachBalancePathAnswersItsOwnKind(t *testing.T) {
	pooled := pooledFixture(t, [4]int64{})
	if w := pooled.get("/v1/key/balance"); w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "GET /v1/team/balance") {
		t.Errorf("pooled key on the key path: %d %s", w.Code, w.Body)
	}
	capped := newFixture(t, jsonEngine(`{}`))
	if w := capped.get("/v1/team/balance"); w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "GET /v1/key/balance") {
		t.Errorf("capped key on the team path: %d %s", w.Code, w.Body)
	}
	if w := capped.get("/v1/key/balance"); w.Code != http.StatusOK {
		t.Errorf("capped key on the key path: %d %s", w.Code, w.Body)
	}
}

// The slice gates the team's pooled keys and no other key of the team.
func TestTheSliceGate(t *testing.T) {
	spent := [4]int64{0, 0, 5 * usdNano, 0}
	cases := []struct {
		name   string
		slices [4]int64
		edit   func(*domain.KeyRecord)
		status int
		reason string
	}{
		{"room in the slice", [4]int64{5 * usdNano, 5 * usdNano, 49 * usdNano / 10, 0}, nil, 200, ""},
		{"the slice spent", spent, nil, 402, "weekly plan limit reached, resets 22 Dec 00:00 UTC"},
		{"a key with its own cap is not gated on the pool", spent, func(k *domain.KeyRecord) { k.Pooled, k.Budget = false, 1000 }, 200, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := pooledFixture(t, tc.slices)
			if tc.edit != nil {
				f.withKey(tc.edit)
			}
			resp := f.post("/openai/v1/chat/completions", `{"model":"qwen3-4b","messages":[]}`)
			if resp.Code != tc.status || !strings.Contains(resp.Body.String(), tc.reason) {
				t.Fatalf("status = %d, body = %s; want %d %q", resp.Code, resp.Body, tc.status, tc.reason)
			}
		})
	}
}

// A served request of a pooled key moves its team's slice and the key's own counter by its cost.
func TestAPooledRequestSpendsThePool(t *testing.T) {
	f := pooledFixture(t, [4]int64{})
	f.store.Routes["qwen3-4b"][0].Pricing = &domain.Pricing{
		ID: "mp1", Rates: map[string]int64{"prompt_tokens": 3e9, "cached_tokens": 3e8, "completion_tokens": 15e9},
		Counters: counters(t),
	}
	if resp := f.post("/openai/v1/chat/completions", `{"model":"qwen3-4b","messages":[]}`); resp.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.Code, resp.Body)
	}
	cost := int64(20*3000 + 80*300 + 20*15000)
	slices := f.store.Teams["test-team"].Slices
	if pool := slices[0] + slices[1] + slices[2] + slices[3]; pool != cost {
		t.Errorf("pool = %d, want %d", pool, cost)
	}
	if spent := f.store.Keys[domain.SHA256Hex(secret)].Spent; spent != cost {
		t.Errorf("the key's own spent = %d, want %d", spent, cost)
	}
}

// A state push carries the allowance and the pooled flag, and leaves the slice counters alone.
func TestAPushCarriesThePoolAndLeavesTheSlicesAlone(t *testing.T) {
	store := memory.New()
	store.Teams["T-1"] = domain.TeamRecord{Slices: [4]int64{0, 700, 0, 0}}
	body := fmt.Sprintf(`{"teams": {"buckets": {"%s": {"hash": "th", "records": [{"team": "T-1", "budget": 20000000000}]}}},
		"keys": {"buckets": {"%s": {"hash": "kh", "records": [
		{"key_hash": "aa", "prefix": "K-1", "team": "T-1", "status": "active", "pooled": true}]}}}}`,
		domain.BucketOf("T-1"), domain.BucketOf("aa"))
	if w := adminCall(t, adminFixture(t, store), http.MethodPost, "/grove-admin/state", body); w.Code != http.StatusOK {
		t.Fatalf("POST state = %d: %s", w.Code, w.Body)
	}
	if team := store.Teams["T-1"]; team.Budget != 20*usdNano || team.Slices[1] != 700 || !store.Keys["aa"].Pooled {
		t.Errorf("team = %+v, key = %+v; want the allowance, the slice kept, the key pooled", team, store.Keys["aa"])
	}
}
