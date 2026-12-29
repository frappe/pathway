package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/frappe/pathway/internal/config"
	"github.com/frappe/pathway/internal/domain"
	"github.com/frappe/pathway/internal/observability"
	"github.com/frappe/pathway/internal/repository"
	"github.com/frappe/pathway/internal/repository/memory"
	"github.com/frappe/pathway/internal/service/provisioning"
)

// The pull as the control plane runs it: every unacknowledged bucket comes back grouped by drain
// id, an ack names the buckets it recorded and keeps them for the retention window, an unacked one
// keeps coming back, and ?keys= names prefixes, which match their buckets.
func TestTheDrainAckCycle(t *testing.T) {
	store := memory.New()
	day := domain.DayOf(time.Now())
	k1 := repository.UsageBucket("K-1", time.Now())
	store.Usage[k1] = map[string]int64{"request_count": 3}
	store.Usage["K-2"] = map[string]int64{"request_count": 1} // from before buckets carried a day
	handler := adminFixture(t, store)

	get := func(path string) repository.Drains {
		w := adminCall(t, handler, http.MethodGet, path, "")
		var p struct {
			Drains repository.Drains `json:"drains"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &p) != nil || p.Drains == nil {
			t.Fatalf("GET %s = %d: %s", path, w.Code, w.Body)
		}
		return p.Drains
	}
	first := get("/grove-admin/usage")
	if len(first) != 1 {
		t.Fatalf("first = %+v, want one drain", first)
	}
	var id string
	for id = range first {
	}
	if first[id]["K-1"][day]["request_count"] != "3" || first[id]["K-2"][""]["request_count"] != "1" {
		t.Fatalf("first = %+v", first)
	}
	w := adminCall(t, handler, http.MethodPost, "/grove-admin/usage/ack", `{"acks": {"`+id+`": {"K-1": ["`+day+`"]}}}`)
	var ack struct {
		OK    bool `json:"ok"`
		Count int  `json:"count"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &ack) != nil || !ack.OK || ack.Count != 1 {
		t.Fatalf("ack = %d: %s", w.Code, w.Body)
	}
	if store.Retained[id+":"+k1] != 3*24*time.Hour {
		t.Errorf("retained %v, want the default three days", store.Retained[id+":"+k1])
	}
	if after := get("/grove-admin/usage"); len(after) != 1 || after[id]["K-2"] == nil || after[id]["K-1"] != nil {
		t.Errorf("after ack = %+v, want only the unacked K-2 again", after)
	}
	if mine := get("/grove-admin/usage?keys=K-1"); len(mine) != 0 {
		t.Errorf("K-1 alone = %+v, want nothing: it was acked and nothing new was metered", mine)
	}
	// A retried ack is harmless.
	if w := adminCall(t, handler, http.MethodPost, "/grove-admin/usage/ack", `{"acks": {"`+id+`": {"K-1": ["`+day+`"]}}}`); w.Code != http.StatusOK {
		t.Errorf("retried ack = %d", w.Code)
	}
}

// The cap check's read: each key's own counter by the id it was pushed under, a key never pushed
// left out, and the drains untouched.
func TestSpentReadsEachKeysOwnCounter(t *testing.T) {
	store := memory.New()
	store.Keys["aa"] = domain.KeyRecord{Spent: 3_000}
	store.Keys["bb"] = domain.KeyRecord{}
	store.Usage[repository.UsageBucket("K-1", time.Now())] = map[string]int64{"request_count": 3}
	handler := adminFixture(t, store)
	get := func(path string) map[string]int64 {
		w := adminCall(t, handler, http.MethodGet, path, "")
		var spent map[string]int64
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &spent) != nil || spent == nil {
			t.Fatalf("GET %s = %d: %s", path, w.Code, w.Body)
		}
		return spent
	}
	if spent := get("/grove-admin/spent?ids=aa,bb,never"); len(spent) != 2 || spent["aa"] != 3_000 || spent["bb"] != 0 {
		t.Errorf("spent = %v, want aa 3000, bb 0, never absent", spent)
	}
	if none := get("/grove-admin/spent"); len(none) != 0 {
		t.Errorf("spent of nothing = %v", none)
	}
	if len(store.Usage) != 1 || len(store.Unacked) != 0 {
		t.Errorf("a read moved usage: live %v, unacked %v", store.Usage, store.Unacked)
	}
}

// A spend correction applies once per id, and names a key this store must already have.
func TestSpendAdjust(t *testing.T) {
	store := memory.New()
	store.Keys["aa"] = domain.KeyRecord{Spent: 3_000}
	handler := adminFixture(t, store)
	body := `{"key": "aa", "delta": -1000, "id": "CD-1"}`

	for i, want := range []struct {
		spent   int64
		applied bool
	}{{2_000, true}, {2_000, false}} {
		w := adminCall(t, handler, http.MethodPost, "/grove-admin/spend-adjust", body)
		var reply struct {
			Spent   int64 `json:"spent"`
			Applied bool  `json:"applied"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &reply) != nil {
			t.Fatalf("call %d = %d: %s", i, w.Code, w.Body)
		}
		if reply.Spent != want.spent || reply.Applied != want.applied {
			t.Errorf("call %d = %+v, want %+v", i, reply, want)
		}
	}
	if w := adminCall(t, handler, http.MethodPost, "/grove-admin/spend-adjust", `{"key": "ghost", "delta": 5, "id": "CD-2"}`); w.Code != http.StatusNotFound {
		t.Errorf("unknown key = %d, want 404", w.Code)
	}
	if w := adminCall(t, handler, http.MethodPost, "/grove-admin/spend-adjust", `{"key": "aa", "delta": 5}`); w.Code != http.StatusBadRequest {
		t.Errorf("no id = %d, want 400", w.Code)
	}
}

// patchServer is a gateway whose store ships two patches, the second of which fails.
func patchServer(maintenance *bool, patchLog io.Writer) *Server {
	logs := observability.Discard()
	repos := memory.New().Repositories()
	repos.Patches = []string{"first", "second"}
	repos.Migrate = func(_ context.Context, patch string) (string, error) {
		if patch == "second" {
			return "", errors.New("store gone")
		}
		return patch + " ran", nil
	}
	return New(config.Config{AdminToken: "admin-token"}, Services{
		Provisioning: provisioning.New(repos, logs.Process),
		ProviderKeys: repos.ProviderKeys,
		Maintenance:  func() bool { return *maintenance },
		Version:      "v0.0.9",
		Patch:        slog.New(slog.NewJSONHandler(patchLog, nil)),
	}, logs.Process)
}

// The control plane reads which patches this binary ships, in order, and which release answered.
func TestTheBoxListsItsPatchesAndItsVersion(t *testing.T) {
	maintenance := false
	w := adminCall(t, patchServer(&maintenance, io.Discard).AdminHandler(), http.MethodGet, "/grove-admin/patches", "")
	var answer struct {
		Version string   `json:"version"`
		Patches []string `json:"patches"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &answer) != nil ||
		answer.Version != "v0.0.9" || !slices.Equal(answer.Patches, []string{"first", "second"}) {
		t.Fatalf("patches = %d %s, want 200 with v0.0.9 and both in order", w.Code, w.Body.String())
	}
}

// A patch runs only on a box in maintenance with nothing in flight: until then the build it
// replaced may still be writing the old shape. The one named runs, and what it did comes back.
func TestAPatchRunsOnlyInMaintenanceWithNothingInFlight(t *testing.T) {
	maintenance := false
	server := patchServer(&maintenance, io.Discard)
	migrate := func() (int, string) {
		w := adminCall(t, server.AdminHandler(), http.MethodPost, "/grove-admin/migrate", `{"patch":"first"}`)
		return w.Code, w.Body.String()
	}
	if code, body := migrate(); code != http.StatusConflict {
		t.Fatalf("out of maintenance = %d %s, want 409", code, body)
	}
	maintenance = true
	server.inFlight.Store(1)
	if code, body := migrate(); code != http.StatusConflict {
		t.Fatalf("with a request in flight = %d %s, want 409", code, body)
	}
	server.inFlight.Store(0)
	var answer struct {
		Patch string `json:"patch"`
		Did   string `json:"did"`
	}
	if code, body := migrate(); code != http.StatusOK || json.Unmarshal([]byte(body), &answer) != nil ||
		answer.Patch != "first" || answer.Did != "first ran" {
		t.Fatalf("drained in maintenance = %d %s, want 200 saying what first did", code, body)
	}
}

// A patch that fails is a 500 that names it, and one this binary does not ship is a 400: the
// control plane records either against the store.
func TestAFailedOrUnknownPatchIsRefusedByName(t *testing.T) {
	maintenance := true
	server := patchServer(&maintenance, io.Discard)
	for _, c := range []struct {
		body, says string
		code       int
	}{
		{`{"patch":"second"}`, "patch second failed: store gone", http.StatusInternalServerError},
		{`{"patch":"third"}`, `no patch named \"third\"`, http.StatusBadRequest},
		{`{}`, `no patch named \"\"`, http.StatusBadRequest},
		{`{"patch":"first","all":true}`, "unknown field", http.StatusBadRequest},
	} {
		w := adminCall(t, server.AdminHandler(), http.MethodPost, "/grove-admin/migrate", c.body)
		if w.Code != c.code || !strings.Contains(w.Body.String(), c.says) {
			t.Errorf("%s = %d %s, want %d saying %q", c.body, w.Code, w.Body.String(), c.code, c.says)
		}
	}
}

// The patch log holds every run: a line as it starts, then what it did or why it failed, each with
// the patch's name. A request refused before the patch ran writes none.
func TestEachPatchRunIsInThePatchLog(t *testing.T) {
	maintenance := true
	var lines bytes.Buffer
	handler := patchServer(&maintenance, &lines).AdminHandler()
	for _, body := range []string{`{"patch":"first"}`, `{"patch":"second"}`, `{"patch":"third"}`} {
		adminCall(t, handler, http.MethodPost, "/grove-admin/migrate", body)
	}
	written := strings.Split(strings.TrimSpace(lines.String()), "\n")
	want := []string{
		`"msg":"patch started","patch":"first"`,
		`"msg":"patch ran","patch":"first","did":"first ran"`,
		`"msg":"patch started","patch":"second"`,
		`"msg":"patch failed","patch":"second","err":"store gone"`,
	}
	if len(written) != len(want) {
		t.Fatalf("patch log has %d lines, want %d: %s", len(written), len(want), lines.String())
	}
	for i, line := range written {
		if !strings.Contains(line, want[i]) {
			t.Errorf("line %d = %s, want it to hold %s", i, line, want[i])
		}
	}
}
