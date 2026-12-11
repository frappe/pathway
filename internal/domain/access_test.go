package domain

import (
	"testing"
	"time"
)

func set(models ...string) map[string]bool {
	m := map[string]bool{}
	for _, s := range models {
		m[s] = true
	}
	return m
}

// key builds a live, funded key record in a group.
func key(group string) KeyRecord {
	return KeyRecord{Status: "active", Groups: ModelSet(group), Budget: 1_000_000_000_000}
}

func TestEvaluate(t *testing.T) {
	tier := GroupRecord{Models: set("a")}
	overBudget := KeyRecord{Status: "active", Groups: ModelSet("tier"), Limited: true}
	revoked := key("tier")
	revoked.Status = "revoked"
	revokedAndOver := overBudget
	revokedAndOver.Status = "revoked"
	cases := []struct {
		name   string
		rec    KeyRecord
		model  string
		status int
	}{
		{"group grant admits", key("tier"), "a", 200},
		{"model the group does not grant", key("tier"), "b", 403},
		{"revoked key", revoked, "a", 401},
		{"key out of credit", overBudget, "a", 402},
		// The credential is the thing that is wrong, so it is named first.
		{"revoked beats over-budget", revokedAndOver, "a", 401},
		// Fails closed: no group and no allow must not fall through to "everything".
		{"ungrouped with no allow reaches nothing", key(""), "a", 403},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			grp := GroupRecord{}
			if len(tc.rec.Groups) > 0 {
				grp = tier
			}
			got, reason := Evaluate(tc.rec, grp, tc.model)
			if got != tc.status {
				t.Fatalf("status = %d (%q), want %d", got, reason, tc.status)
			}
		})
	}
}

// The key's own lists are deltas on top of the group — the precedence that used to be resolved in
// grove/access.py before the group moved into its own Redis record.
func TestCanUseResolvesTheKeysDeltas(t *testing.T) {
	tier := GroupRecord{Models: set("a", "b")}
	cases := []struct {
		name  string
		rec   KeyRecord
		model string
		want  bool
	}{
		{"allow adds a model the group lacks", KeyRecord{Groups: ModelSet("t"), Allow: set("z")}, "z", true},
		{"allow works without any group", KeyRecord{Allow: set("z")}, "z", true},
		{"deny beats the group's grant", KeyRecord{Groups: ModelSet("t"), Deny: set("b")}, "b", false},
		{"deny beats the key's own allow", KeyRecord{Allow: set("z"), Deny: set("z")}, "z", false},
		{"denying an ungranted model is harmless", KeyRecord{Groups: ModelSet("t"), Deny: set("zzz")}, "a", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			grp := GroupRecord{}
			if len(tc.rec.Groups) > 0 {
				grp = tier
			}
			if got := CanUse(tc.rec, grp, tc.model); got != tc.want {
				t.Fatalf("canUse = %v, want %v", got, tc.want)
			}
		})
	}
}

// Out of credit must win over the model gate: the key is rejected before we check whether the
// model was allowed, so the 402 is not masked by a 403.
func TestEvaluateCreditPrecedence(t *testing.T) {
	rec := KeyRecord{Status: "active", Groups: ModelSet("tier"), Limited: true}
	if got, _ := Evaluate(rec, GroupRecord{Models: set("a")}, "b"); got != 402 {
		t.Fatalf("expected 402 to win over 403, got %d", got)
	}
}

// The cap gate is this box's own view of the key's spend against its cap. The control plane's
// flag — the team's balance is gone — refuses alike, whatever this box's counter says.
func TestEvaluateTheCap(t *testing.T) {
	tier := GroupRecord{Models: set("a")}
	capped := func(spent, budget int64) KeyRecord {
		return KeyRecord{Status: "active", Groups: ModelSet("tier"), Spent: spent, Budget: budget}
	}
	cases := []struct {
		name   string
		rec    KeyRecord
		status int
		reason string
	}{
		{"funded admits", capped(999, 1000), 200, ""},
		{"spent to the ceiling", capped(1000, 1000), 402, "key credits exhausted"},
		{"overspent", capped(1500, 1000), 402, "key credits exhausted"},
		{"no cap pushed", capped(0, 0), 402, "key credits exhausted"},
		{"limited refuses a funded key", KeyRecord{Status: "active", Groups: ModelSet("tier"), Limited: true, Budget: 1000}, 402, "key credits exhausted"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := Evaluate(tc.rec, tier, "a")
			if got != tc.status || reason != tc.reason {
				t.Fatalf("status = %d (%q), want %d (%q)", got, reason, tc.status, tc.reason)
			}
			if tc.rec.Exhausted() != (tc.status != 200) {
				t.Fatalf("Exhausted = %v, want %v", tc.rec.Exhausted(), tc.status != 200)
			}
		})
	}
}

// A pin is honoured against this gateway's geography; an unpinned key serves anywhere, and a
// gateway with no geography of its own refuses every pinned key.
func TestGeographyDenial(t *testing.T) {
	cases := []struct {
		name, pin, gateway string
		want               bool
	}{
		{"unpinned", "", "in", false},
		{"pinned here", "eu", "eu", false},
		{"pinned elsewhere", "eu", "in", true},
		{"gateway without a geography", "eu", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := GeographyDenial(KeyRecord{Geography: tc.pin}, tc.gateway)
			if (err != nil) != tc.want {
				t.Fatalf("denial = %v, want refused %v", err, tc.want)
			}
		})
	}
}

// The team's record decides what was the team's on the key — the verdicts, the flags and the cap
// message — and its limits stand in only where the key names none of its own. The cap and its
// window stay the key's.
func TestUnderTakesTheTeamsVerdicts(t *testing.T) {
	stale := KeyRecord{
		Status: "active", Limited: true, LogPayloads: false, CapMessage: "stale", Budget: 1000, BudgetWindow: WindowTotal,
	}
	team := TeamRecord{
		Limited: false, LogPayloads: true, CapMessage: "trial over",
		Limits:    []Limit{{Metric: "requests", Window: "1m", Value: 5}},
		KeyLimits: []Limit{{Metric: "requests", Window: "1m", Value: 3}},
	}

	got := stale.Under(team, time.Now())
	if got.Limited || !got.LogPayloads || got.CapMessage != "trial over" {
		t.Errorf("under team = %+v, want the team's flags and message over the key's", got)
	}
	if got.Budget != 1000 || got.BudgetWindow != WindowTotal {
		t.Errorf("under team = %+v, want the key's cap and window kept", got)
	}
	if len(got.Limits) != 1 || got.Limits[0].Value != 5 {
		t.Errorf("limits = %+v, want the team's when the key has none", got.Limits)
	}
	own := KeyRecord{Status: "active", Limits: []Limit{{Metric: "requests", Window: "1m", Value: 2}}}
	if got := own.Under(team, time.Now()); got.Limits[0].Value != 2 {
		t.Errorf("limits = %+v, want the key's own to win", got.Limits)
	}

	// The team's per-key rows count under the key, every model together; a key's own stand in.
	holders := Holders(got, "m1")
	if len(holders) != 2 || holders[1].Counter() != "key:" || holders[1].Limits[0].Value != 3 {
		t.Errorf("holders = %+v, want the team's per-key rows under the key", holders)
	}
	pinned := KeyRecord{Status: "active", KeyLimits: []Limit{{Metric: "requests", Window: "1m", Value: 1}}}
	if got := pinned.Under(team, time.Now()); got.KeyLimits[0].Value != 1 {
		t.Errorf("key limits = %+v, want the key's own to win", got.KeyLimits)
	}
}

func dec(day int) time.Time { return time.Date(2026, 12, day, 13, 0, 0, 0, time.UTC) }

func TestTheMonthIsCutInFourSlices(t *testing.T) {
	ends := []string{"2026-12-08", "2026-12-15", "2026-12-22", "2027-01-01"}
	for day, want := range map[int]int{1: 1, 7: 1, 8: 2, 14: 2, 15: 3, 21: 3, 22: 4, 28: 4, 31: 4} {
		if got := SliceOf(dec(day)); got != want {
			t.Errorf("SliceOf(%d Dec) = %d, want %d", day, got, want)
		}
		if got := SliceEnds(dec(day)).Format(time.RFC3339); got != ends[want-1]+"T00:00:00Z" {
			t.Errorf("SliceEnds(%d Dec) = %s, want %s", day, got, ends[want-1])
		}
	}
	// The slice is the UTC day's: 02:00 on the 8th in India is still the 7th.
	india := time.Date(2026, 12, 8, 2, 0, 0, 0, time.FixedZone("IST", 5*3600+1800))
	if got := SliceOf(india); got != 1 {
		t.Errorf("SliceOf(8 Dec 02:00 IST) = %d, want 1", got)
	}
}

// A pooled key is gated on its team's slice and nothing else: not the month, not a cap of its own.
func TestAPooledKeyIsGatedOnItsTeamsSlice(t *testing.T) {
	const usd = int64(1e9)
	pooled := KeyRecord{Status: "active", Pooled: true}
	team := TeamRecord{Budget: 20 * usd, Slices: [4]int64{5 * usd, 0, 21 * usd / 10, 0}, CapMessage: "trial over"}

	key := pooled.Under(team, dec(16))
	if key.Budget != 20*usd || key.Spent != 71*usd/10 || key.SliceBudget != 5*usd || key.SliceSpent != 21*usd/10 {
		t.Errorf("under the pool = %+v, want the month 7.10 of 20 and the slice 2.10 of 5", key)
	}
	if !key.SliceEnds.Equal(time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)) || key.Exhausted() {
		t.Errorf("slice ends %s, exhausted %v; want 22 Dec and room", key.SliceEnds, key.Exhausted())
	}

	cases := []struct {
		name   string
		key    KeyRecord
		status int
		reason string
	}{
		{"the slice spent names its reset", pooled.Under(TeamRecord{Budget: 20 * usd, Slices: [4]int64{0, 0, 5 * usd, 0}, CapMessage: "trial over"}, dec(16)),
			402, "weekly plan limit reached, resets 22 Dec 00:00 UTC"},
		{"the last slice resets with the month", pooled.Under(TeamRecord{Budget: 20 * usd, Slices: [4]int64{0, 0, 0, 5 * usd}}, dec(25)),
			402, "weekly plan limit reached, resets 1 Jan 00:00 UTC"},
		{"a slice that overshot takes nothing from a later one", pooled.Under(TeamRecord{Budget: 20 * usd, Slices: [4]int64{53 * usd / 10, 53 * usd / 10, 53 * usd / 10, 41 * usd / 10}}, dec(25)),
			200, ""},
		{"an idle slice is gone, not carried", pooled.Under(TeamRecord{Budget: 20 * usd, Slices: [4]int64{0, 0, 5 * usd, 0}}, dec(16)),
			402, "weekly plan limit reached, resets 22 Dec 00:00 UTC"},
		{"no allowance", pooled.Under(TeamRecord{CapMessage: "trial over"}, dec(16)), 402, "key credits exhausted"},
		{"no team record", pooled, 402, "key credits exhausted"},
		{"a limited team keeps the default", pooled.Under(TeamRecord{Budget: 20 * usd, Limited: true}, dec(16)), 402, "key credits exhausted"},
		{"a key with its own cap ignores the pool", KeyRecord{Status: "active", Budget: 10, Spent: 1}.Under(TeamRecord{Slices: [4]int64{0, 0, 5 * usd, 0}}, dec(16)),
			200, ""},
	}
	for _, tc := range cases {
		if status, reason := Evaluate(tc.key, GroupRecord{Models: set("m")}, "m"); status != tc.status || reason != tc.reason {
			t.Errorf("%s: %d %q, want %d %q", tc.name, status, reason, tc.status, tc.reason)
		}
	}
}
