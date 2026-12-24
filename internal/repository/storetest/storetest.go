// Package storetest is the contract every store answers to, run against each implementation: memory
// on every `go test`, redis under the live tag. Every service and transport test runs against
// memory, so this is what keeps memory honest — a fake that drifted from redis would leave those
// tests green over a gateway that is not.
package storetest

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/frappe/pathway/internal/domain"
	"github.com/frappe/pathway/internal/repository"
)

// Run runs the contract, one fresh store per case from open.
func Run(t *testing.T, open func(t *testing.T) repository.Store) {
	cases := []struct {
		name string
		run  func(t *testing.T, store repository.Store)
	}{
		{"KeysResolveWhatWasPushed", keysResolveWhatWasPushed},
		{"AdjustSpentAppliesOncePerID", adjustSpentAppliesOncePerID},
		{"AnUnpushedGroupIsTheZeroValue", anUnpushedGroupIsTheZeroValue},
		{"RoutesListModelsSortedAndDelete", routesListModelsSortedAndDelete},
		{"ASessionPinsItsEngine", aSessionPinsItsEngine},
		{"InFlightCountsClaimsInTheOrderAsked", inFlightCountsClaimsInTheOrderAsked},
		{"ASuccessClearsTheFailures", aSuccessClearsTheFailures},
		{"ProviderKeysTakeClears", providerKeysTakeClears},
		{"AdmitTakesTheLastSlotOnce", admitTakesTheLastSlotOnce},
		{"TwiceATokenCeilingSpendsTheNextWindow", twiceATokenCeilingSpendsTheNextWindow},
		{"ADrainIsResentUntilAcked", aDrainIsResentUntilAcked},
		{"UsageFollowsTheTeamOfAKeyPush", usageFollowsTheKeysTeam(pushKey)},
		{"UsageFollowsTheTeamOfAStatePush", usageFollowsTheKeysTeam(pushState)},
		{"SpentIsEachKeysOwnCounter", spentIsEachKeysOwnCounter},
		{"AKeyCountsItsSpendPerWindow", aKeyCountsItsSpendPerWindow},
		{"AKeyCarriesItsCapMessage", aKeyCarriesItsCapMessage},
		{"AKeyUnderANewIDKeepsItsSpend", aKeyUnderANewIDKeepsItsSpend},
		{"CarrySpendMovesNoCounterAlreadyCarried", carrySpendMovesNoCounterAlreadyCarried},
		{"ATeamCarriesItsAllowedIPs", aTeamCarriesItsAllowedIPs},
		{"ATeamCarriesItsSessionCap", aTeamCarriesItsSessionCap},
		{"AReplayLandsOnce", aReplayLandsOnce},
		{"ARequestSentTwiceLandsOnce", aRequestSentTwiceLandsOnce},
		{"AnAccrualWithNoIDIsRefused", anAccrualWithNoIDIsRefused},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { c.run(t, open(t)) })
	}
}

var ctx = context.Background()

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func keysResolveWhatWasPushed(t *testing.T, store repository.Store) {
	if _, found, err := store.Keys.Resolve(ctx, "never"); err != nil || found {
		t.Fatalf("unpushed key: found=%v err=%v, want not found", found, err)
	}
	must(t, store.Keys.Upsert(ctx, []repository.KeyUpsert{{MeterID: "k1", Prefix: "abc", Status: "active"}}))
	holder, found, err := store.Keys.Resolve(ctx, "k1")
	if err != nil || !found || holder.Key.KeyPrefix != "abc" || holder.Key.Status != "active" {
		t.Fatalf("pushed key: %+v found=%v err=%v", holder.Key, found, err)
	}
	// Delete answers how many ids it was named, not how many were there.
	if n, err := store.Keys.Delete(ctx, []string{"k1", "never", ""}); err != nil || n != 2 {
		t.Fatalf("Delete = %d, %v, want 2", n, err)
	}
	if _, found, _ := store.Keys.Resolve(ctx, "k1"); found {
		t.Fatal("deleted key still resolves")
	}
}

func adjustSpentAppliesOncePerID(t *testing.T, store repository.Store) {
	if _, _, found, err := store.Keys.AdjustSpent(ctx, "never", "a1", 5); err != nil || found {
		t.Fatalf("unpushed key: found=%v err=%v", found, err)
	}
	must(t, store.Keys.Upsert(ctx, []repository.KeyUpsert{{MeterID: "k1", Prefix: "abc", Status: "active"}}))
	if spent, applied, found, err := store.Keys.AdjustSpent(ctx, "k1", "a1", 300); err != nil || !applied || !found || spent != 300 {
		t.Fatalf("first: spent=%d applied=%v found=%v err=%v", spent, applied, found, err)
	}
	if spent, applied, _, err := store.Keys.AdjustSpent(ctx, "k1", "a1", 300); err != nil || applied || spent != 300 {
		t.Fatalf("repeat: spent=%d applied=%v err=%v, want 300 unapplied", spent, applied, err)
	}
}

func anUnpushedGroupIsTheZeroValue(t *testing.T, store repository.Store) {
	group, err := store.Groups.Get(ctx, "never")
	if err != nil || len(group.Models) != 0 {
		t.Fatalf("Get = %+v, %v, want the zero value", group, err)
	}
}

func routesListModelsSortedAndDelete(t *testing.T, store repository.Store) {
	route := domain.Route{EngineURL: "http://e1", Healthy: true}
	must(t, store.Ping(ctx))
	for _, model := range []string{"zeta", "alpha"} {
		must(t, store.Routes.Replace(ctx, model, []domain.Route{route, route}))
	}
	if models, err := store.Routes.Models(ctx); err != nil || !slices.Equal(models, []string{"alpha", "zeta"}) {
		t.Fatalf("Models = %v, %v", models, err)
	}
	if routes, err := store.Routes.Get(ctx, "alpha"); err != nil || len(routes) != 2 || routes[0].EngineURL != "http://e1" {
		t.Fatalf("Get = %+v, %v", routes, err)
	}
	tables, err := store.Routes.Tables(ctx, []string{"alpha", "never"})
	if err != nil || len(tables) != 1 || len(tables["alpha"]) != 2 {
		t.Fatalf("Tables = %+v, %v, want alpha alone", tables, err)
	}
	must(t, store.Routes.DeleteModels(ctx, []string{"zeta"}))
	if models, _ := store.Routes.Models(ctx); !slices.Equal(models, []string{"alpha"}) {
		t.Fatalf("after delete Models = %v", models)
	}
}

func aSessionPinsItsEngine(t *testing.T, store repository.Store) {
	if state, err := store.InFlight.PickState(ctx, "s1", nil); err != nil || state.Sticky != "" {
		t.Fatalf("unpinned: %q, %v", state.Sticky, err)
	}
	must(t, store.Sessions.Pin(ctx, "s1", "http://e1", time.Minute))
	if state, err := store.InFlight.PickState(ctx, "s1", nil); err != nil || state.Sticky != "http://e1" {
		t.Fatalf("pinned: %q, %v", state.Sticky, err)
	}
}

func inFlightCountsClaimsInTheOrderAsked(t *testing.T, store repository.Store) {
	must(t, store.InFlight.Claim(ctx, "http://e1", "r1"))
	must(t, store.InFlight.Claim(ctx, "http://e1", "r2"))
	must(t, store.InFlight.Claim(ctx, "http://e2", "r3"))
	must(t, store.InFlight.Release(ctx, "http://e1", "r1"))
	engines := []string{"http://e2", "http://none", "http://e1"}
	counts, err := store.InFlight.Counts(ctx, engines)
	if err != nil || !slices.Equal(counts, []int{1, 0, 1}) {
		t.Fatalf("Counts = %v, %v, want [1 0 1]", counts, err)
	}
	// The pin rides the same read as the counts, and must not shift them.
	must(t, store.Sessions.Pin(ctx, "s2", "http://e2", time.Minute))
	state, err := store.InFlight.PickState(ctx, "s2", engines)
	if err != nil || state.Sticky != "http://e2" || !slices.Equal(state.InFlight, counts) || !slices.Equal(state.Failures, []int{0, 0, 0}) {
		t.Fatalf("PickState = %+v, %v", state, err)
	}
}

func aSuccessClearsTheFailures(t *testing.T, store repository.Store) {
	must(t, store.Health.RecordFailure(ctx, "a"))
	must(t, store.Health.RecordFailure(ctx, "a"))
	must(t, store.Health.RecordFailure(ctx, "b"))
	must(t, store.Health.RecordSuccess(ctx, "b"))
	state, err := store.InFlight.PickState(ctx, "", []string{"b", "a", "none"})
	if err != nil || !slices.Equal(state.Failures, []int{0, 2, 0}) {
		t.Fatalf("Failures = %v, %v, want [0 2 0]", state.Failures, err)
	}
}

func providerKeysTakeClears(t *testing.T, store repository.Store) {
	must(t, store.ProviderKeys.Count(ctx, "p1", 200))
	must(t, store.ProviderKeys.Count(ctx, "p1", 429))
	stats, err := store.ProviderKeys.Take(ctx, []string{"p1", "never"})
	if err != nil || stats["p1"].Requests != 2 || stats["p1"].OK != 1 || stats["p1"].RateLimited != 1 || stats["never"].Requests != 0 {
		t.Fatalf("Take = %+v, %v", stats, err)
	}
	if again, _ := store.ProviderKeys.Take(ctx, []string{"p1"}); again["p1"].Requests != 0 {
		t.Fatalf("second Take = %+v, want zero", again["p1"])
	}
}

func admitTakesTheLastSlotOnce(t *testing.T, store repository.Store) {
	one := []domain.Limit{{Metric: domain.LimitRequests, Window: "1h", Value: 1}}
	team := []domain.Holder{{Kind: domain.HolderTeam, ID: "t1", Model: "m", Limits: one}}
	now := time.Now()
	if spent, err := store.Limits.Admit(ctx, team, now); err != nil || len(spent) != 0 {
		t.Fatalf("first Admit = %v, %v, want admitted", spent, err)
	}
	if spent, err := store.Limits.Admit(ctx, team, now); err != nil || len(spent) != 1 || spent[0].Holder.Kind != domain.HolderTeam {
		t.Fatalf("second Admit = %v, %v, want the team's limit spent", spent, err)
	}
	other := []domain.Holder{{Kind: domain.HolderTeam, ID: "t1", Model: "other", Limits: one}}
	if spent, _ := store.Limits.Admit(ctx, other, now); len(spent) != 0 {
		t.Fatalf("another model's Admit = %v, want its own window", spent)
	}
	// Two holders in one call: the key's lower row is the one spent, and the refusal counts
	// nothing on the team's either.
	both := []domain.Holder{
		{Kind: domain.HolderTeam, ID: "t2", Model: "m", Limits: []domain.Limit{{Metric: domain.LimitRequests, Window: "1h", Value: 5}}},
		{Kind: domain.HolderKey, ID: "k1", Model: "m", Limits: one},
	}
	if spent, err := store.Limits.Admit(ctx, both, now); err != nil || len(spent) != 0 {
		t.Fatalf("both holders = %v, %v, want admitted", spent, err)
	}
	if spent, err := store.Limits.Admit(ctx, both, now); err != nil || len(spent) != 1 || spent[0].Holder.Kind != domain.HolderKey {
		t.Fatalf("both again = %v, %v, want the key's limit spent", spent, err)
	}
	if spent, _ := store.Limits.Admit(ctx, both[:1], now); len(spent) != 0 {
		t.Fatalf("the team alone = %v, want room: a refusal counted nothing", spent)
	}
}

func twiceATokenCeilingSpendsTheNextWindow(t *testing.T, store repository.Store) {
	limit := domain.Limit{Metric: domain.LimitTokens, Window: "1h", Value: 100}
	team := []domain.Holder{{Kind: domain.HolderTeam, ID: "t3", Model: "m", Limits: []domain.Limit{limit}}}
	now := time.Now()
	// 70 under the ceiling, then 180 that take it to 250: past twice the ceiling.
	must(t, store.Limits.Debit(ctx, team, 70, now))
	must(t, store.Limits.Debit(ctx, team, 180, now))
	if spent, err := store.Limits.Admit(ctx, team, now); err != nil || len(spent) != 1 || !spent[0].Carried {
		t.Fatalf("Admit this hour = %+v, %v; want the limit spent, and the next hour with it", spent, err)
	}
	next := limit.Next(now)
	if spent, err := store.Limits.Admit(ctx, team, next); err != nil || len(spent) != 1 || spent[0].Carried {
		t.Fatalf("Admit the next hour = %+v, %v; want it spent, and the one after not", spent, err)
	}
	if spent, err := store.Limits.Admit(ctx, team, limit.Next(next)); err != nil || len(spent) != 0 {
		t.Fatalf("Admit two hours on = %+v, %v; want a clean window", spent, err)
	}
	// Short of twice the ceiling, the next hour is whole.
	other := []domain.Holder{{Kind: domain.HolderTeam, ID: "t3", Model: "other", Limits: []domain.Limit{limit}}}
	must(t, store.Limits.Debit(ctx, other, 199, now))
	if spent, _ := store.Limits.Admit(ctx, other, now); len(spent) != 1 || spent[0].Carried {
		t.Fatalf("Admit after 199 of 100 = %+v, want this hour spent and the next not", spent)
	}
	if spent, _ := store.Limits.Admit(ctx, other, next); len(spent) != 0 {
		t.Fatalf("the hour after 199 of 100 = %+v, want room", spent)
	}
}

func accrual(id string) repository.Accrual {
	return repository.Accrual{ID: id, Prefix: "abc", Fields: map[string]int64{"request_count": 1}}
}

// requests sums request_count over every day a drain id carries for prefix abc.
func requests(drains repository.Drains, id string) int {
	n := 0
	for _, counters := range drains[id]["abc"] {
		count, _ := strconv.Atoi(counters["request_count"])
		n += count
	}
	return n
}

func aDrainIsResentUntilAcked(t *testing.T, store repository.Store) {
	must(t, store.Usage.Accrue(ctx, accrual("r1")))
	first, err := store.Usage.Drain(ctx, "d1", nil)
	if err != nil || requests(first, "d1") != 1 {
		t.Fatalf("first Drain = %v, %v", first, err)
	}
	must(t, store.Usage.Accrue(ctx, accrual("r2")))
	second, err := store.Usage.Drain(ctx, "d2", nil)
	if err != nil || requests(second, "d1") != 1 || requests(second, "d2") != 1 {
		t.Fatalf("second Drain = %v, %v, want d1 resent beside d2", second, err)
	}
	acks := repository.Acks{"d1": {}}
	for day := range second["d1"]["abc"] {
		acks["d1"]["abc"] = append(acks["d1"]["abc"], day)
	}
	if n, err := store.Usage.Ack(ctx, acks, time.Hour); err != nil || n != 1 {
		t.Fatalf("Ack = %d, %v, want 1", n, err)
	}
	third, err := store.Usage.Drain(ctx, "d3", nil)
	if err != nil || requests(third, "d1") != 0 || requests(third, "d2") != 1 {
		t.Fatalf("after ack Drain = %v, %v, want d2 only", third, err)
	}
}

func heldBy(team string) []repository.KeyUpsert {
	return []repository.KeyUpsert{{MeterID: "k1", Prefix: "abc", Team: team, Status: "active"}}
}

// The two ways a key's record reaches a store.
func pushKey(t *testing.T, store repository.Store, team string) {
	must(t, store.Keys.Upsert(ctx, heldBy(team)))
}

func pushState(t *testing.T, store repository.Store, team string) {
	keys := map[string]repository.KeyBucket{domain.BucketOf("k1"): {Hash: team, Records: heldBy(team)}}
	_, err := store.State.Apply(ctx, repository.StatePush{Keys: keys})
	must(t, err)
}

// stamps is every counter of drains as "<team>:<requests>", sorted.
func stamps(drains repository.Drains) []string {
	var out []string
	for _, keys := range drains {
		for _, days := range keys {
			for _, counters := range days {
				out = append(out, counters["team"]+":"+counters["request_count"])
			}
		}
	}
	slices.Sort(out)
	return out
}

// A request is counted under the team its key's record names then, whichever push wrote the record:
// a moved key with no request after leaves its counter the old team's; the first request after sets
// that counter aside under an id of the box's own, there and back; a request sent again after the
// move moves nothing; one of a key the store does not hold is counted unstamped.
func usageFollowsTheKeysTeam(push func(*testing.T, repository.Store, string)) func(*testing.T, repository.Store) {
	return func(t *testing.T, store repository.Store) {
		count := func(id string) {
			a := accrual(id)
			a.Key = "k1"
			must(t, store.Usage.Accrue(ctx, a))
		}
		push(t, store, "trial")
		count("r1")
		count("r2")
		push(t, store, "customer")
		drained, err := store.Usage.Drain(ctx, "d1", nil)
		if err != nil || !slices.Equal(stamps(drained), []string{"trial:2"}) {
			t.Fatalf("moved with no request after = %v, %v, want the trial's two alone", drained, err)
		}
		count("r3")
		push(t, store, "trial")
		count("r4")
		count("r3")
		unheld := repository.Accrual{ID: "r5", Prefix: "xyz", Fields: map[string]int64{"request_count": 1}}
		must(t, store.Usage.Accrue(ctx, unheld))
		drained, err = store.Usage.Drain(ctx, "d2", nil)
		want := []string{":1", "customer:1", "trial:1", "trial:2"}
		if err != nil || !slices.Equal(stamps(drained), want) || requests(drained, "d2") != 1 {
			t.Fatalf("there and back = %v, %v, want %v, the customer's one under the box's own id", drained, err, want)
		}
	}
}

func spentIsEachKeysOwnCounter(t *testing.T, store repository.Store) {
	must(t, store.Keys.Upsert(ctx, []repository.KeyUpsert{
		{MeterID: "k1", Prefix: "abc", Status: "active"}, {MeterID: "k2", Prefix: "def", Status: "active"},
	}))
	if _, _, _, err := store.Keys.AdjustSpent(ctx, "k1", "a1", 300); err != nil {
		t.Fatal(err)
	}
	spent, err := store.Keys.Spent(ctx, []string{"k1", "k2", "never"})
	if err != nil || len(spent) != 2 || spent["k1"] != 300 || spent["k2"] != 0 {
		t.Fatalf("Spent = %v, %v; want k1 300, k2 0, never absent", spent, err)
	}
	if none, err := store.Keys.Spent(ctx, nil); err != nil || len(none) != 0 {
		t.Fatalf("Spent of nothing = %v, %v", none, err)
	}
}

// A push that moves a key's budget window reads that window's field: a total key spent for good
// starts the month at 0, and finds its total again when moved back. Spent answers the same field.
func aKeyCountsItsSpendPerWindow(t *testing.T, store repository.Store) {
	total := repository.KeyUpsert{MeterID: "k1", Prefix: "abc", Status: "active", Budget: 500, BudgetWindow: domain.WindowTotal}
	month := total
	month.BudgetWindow = domain.WindowMonth
	must(t, store.Keys.Upsert(ctx, []repository.KeyUpsert{total}))
	if _, _, _, err := store.Keys.AdjustSpent(ctx, "k1", "w1", 500); err != nil {
		t.Fatal(err)
	}
	if holder, _, err := store.Keys.Resolve(ctx, "k1"); err != nil || !holder.Key.Exhausted() {
		t.Fatalf("total key at its cap = %+v, %v; want exhausted", holder.Key, err)
	}
	must(t, store.Keys.Upsert(ctx, []repository.KeyUpsert{month}))
	holder, _, err := store.Keys.Resolve(ctx, "k1")
	if err != nil || holder.Key.Spent != 0 || holder.Key.Exhausted() {
		t.Fatalf("moved to the month = %+v, %v; want 0 spent", holder.Key, err)
	}
	if spent, err := store.Keys.Spent(ctx, []string{"k1"}); err != nil || spent["k1"] != 0 {
		t.Fatalf("Spent on the month = %v, %v; want 0", spent, err)
	}
	if _, _, _, err := store.Keys.AdjustSpent(ctx, "k1", "w2", 100); err != nil {
		t.Fatal(err)
	}
	must(t, store.Keys.Upsert(ctx, []repository.KeyUpsert{total}))
	if holder, _, err := store.Keys.Resolve(ctx, "k1"); err != nil || holder.Key.Spent != 500 {
		t.Fatalf("moved back to total = %+v, %v; want its 500 again", holder.Key, err)
	}
	if spent, err := store.Keys.Spent(ctx, []string{"k1"}); err != nil || spent["k1"] != 500 {
		t.Fatalf("Spent back on total = %v, %v; want 500", spent, err)
	}
}

func aReplayLandsOnce(t *testing.T, store repository.Store) {
	if landed, err := store.Usage.Replay(ctx, accrual("r1")); err != nil || !landed {
		t.Fatalf("first Replay = %v, %v", landed, err)
	}
	if landed, err := store.Usage.Replay(ctx, accrual("r1")); err != nil || landed {
		t.Fatalf("second Replay = %v, %v, want not landed", landed, err)
	}
	if drained, _ := store.Usage.Drain(ctx, "d1", nil); requests(drained, "d1") != 1 {
		t.Fatalf("Drain = %v, want one request", drained)
	}
}

// The adds are not safe to run twice, and a write can be sent twice: by the client, after a reply
// it lost, and by the spool, for a line whose first write did land. Either lands nothing more.
func aRequestSentTwiceLandsOnce(t *testing.T, store repository.Store) {
	must(t, store.Keys.Upsert(ctx, []repository.KeyUpsert{{MeterID: "k1", Prefix: "abc", Status: "active"}}))
	charged := accrual("r1")
	charged.Key, charged.Cost = "k1", 250
	must(t, store.Usage.Accrue(ctx, charged))
	must(t, store.Usage.Accrue(ctx, charged))
	if landed, err := store.Usage.Replay(ctx, charged); err != nil || landed {
		t.Fatalf("Replay after Accrue = %v, %v, want not landed", landed, err)
	}
	if spent, err := store.Keys.Spent(ctx, []string{"k1"}); err != nil || spent["k1"] != 250 {
		t.Fatalf("Spent = %v, %v; want 250, charged once", spent, err)
	}
	if drained, _ := store.Usage.Drain(ctx, "d1", nil); requests(drained, "d1") != 1 {
		t.Fatalf("Drain = %v, want one request", drained)
	}
}

// With no ID every such request would share one marker, and all but the first be dropped.
func anAccrualWithNoIDIsRefused(t *testing.T, store repository.Store) {
	if err := store.Usage.Accrue(ctx, accrual("")); !errors.Is(err, repository.ErrUnnamedAccrual) {
		t.Fatalf("Accrue with no ID = %v, want ErrUnnamedAccrual", err)
	}
	if drained, _ := store.Usage.Drain(ctx, "d1", nil); requests(drained, "d1") != 0 {
		t.Fatalf("Drain = %v, want nothing landed", drained)
	}
}

// A team's pushed address ranges read back beside its key, and a push without them clears them.
func aTeamCarriesItsAllowedIPs(t *testing.T, store repository.Store) {
	must(t, store.Keys.Upsert(ctx, heldBy("T-1")))
	for _, c := range []struct {
		list string
		want int
	}{{"203.0.113.0/24,198.51.100.7/32", 2}, {"", 0}} {
		rec := repository.TeamUpsert{Team: "T-1", AllowedIPs: c.list}
		_, err := store.State.Apply(ctx, repository.StatePush{Teams: map[string]repository.TeamBucket{
			domain.BucketOf("T-1"): {Hash: "h", Records: []repository.TeamUpsert{rec}},
		}})
		must(t, err)
		holder, _, err := store.Keys.Resolve(ctx, "k1")
		if err != nil || holder.Team == nil || len(holder.Team.AllowedIPs) != c.want {
			t.Fatalf("pushed %q: team = %+v, %v; want %d ranges", c.list, holder.Team, err, c.want)
		}
	}
}

// A team's pushed cap on realtime sessions reads back beside its key, and a push without one lifts it.
func aTeamCarriesItsSessionCap(t *testing.T, store repository.Store) {
	must(t, store.Keys.Upsert(ctx, heldBy("T-1")))
	for _, want := range []int64{4, 0} {
		rec := repository.TeamUpsert{Team: "T-1", MaxRealtimeSessions: want}
		_, err := store.State.Apply(ctx, repository.StatePush{Teams: map[string]repository.TeamBucket{
			domain.BucketOf("T-1"): {Hash: "h", Records: []repository.TeamUpsert{rec}},
		}})
		must(t, err)
		holder, _, err := store.Keys.Resolve(ctx, "k1")
		if err != nil || holder.Team == nil || holder.Team.MaxRealtimeSessions != want {
			t.Fatalf("pushed %d: team = %+v, %v", want, holder.Team, err)
		}
	}
}

// A pushed cap message reads back off the key, and a push without one clears it.
func aKeyCarriesItsCapMessage(t *testing.T, store repository.Store) {
	rec := repository.KeyUpsert{MeterID: "k1", Prefix: "abc", Status: "active", Budget: 5, CapMessage: "trial over"}
	must(t, store.Keys.Upsert(ctx, []repository.KeyUpsert{rec}))
	if holder, _, err := store.Keys.Resolve(ctx, "k1"); err != nil || holder.Key.CapMessage != "trial over" {
		t.Fatalf("pushed = %+v, %v; want the message", holder.Key, err)
	}
	rec.CapMessage = ""
	must(t, store.Keys.Upsert(ctx, []repository.KeyUpsert{rec}))
	if holder, _, err := store.Keys.Resolve(ctx, "k1"); err != nil || holder.Key.CapMessage != "" {
		t.Fatalf("cleared = %+v, %v; want blank", holder.Key, err)
	}
}

// A key's spend is counted under its prefix: a push that brings the key under a new id and drops
// the old one, as a rotated secret does, finds what it spent, and the next charge counts on.
func aKeyUnderANewIDKeepsItsSpend(t *testing.T, store repository.Store) {
	key := repository.KeyUpsert{MeterID: "old", Prefix: "abc", Status: "active", Budget: 500, BudgetWindow: domain.WindowTotal}
	must(t, store.Keys.Upsert(ctx, []repository.KeyUpsert{key}))
	if _, _, _, err := store.Keys.AdjustSpent(ctx, "old", "r1", 300); err != nil {
		t.Fatal(err)
	}
	key.MeterID = "new"
	push := repository.StatePush{Keys: map[string]repository.KeyBucket{
		domain.BucketOf("old"): {},
		domain.BucketOf("new"): {Hash: "h", Records: []repository.KeyUpsert{key}},
	}}
	for range 2 {
		_, err := store.State.Apply(ctx, push)
		must(t, err)
	}
	if _, found, err := store.Keys.Resolve(ctx, "old"); err != nil || found {
		t.Fatalf("the old id resolves: found %v, %v", found, err)
	}
	charged := accrual("r2")
	charged.Key, charged.Cost = "new", 50
	must(t, store.Usage.Accrue(ctx, charged))
	holder, found, err := store.Keys.Resolve(ctx, "new")
	if err != nil || !found || holder.Key.Spent != 350 {
		t.Fatalf("the new id = %+v, %v, %v; want the 300 it spent and the 50 after", holder.Key, found, err)
	}
	if spent, err := store.Keys.Spent(ctx, []string{"new"}); err != nil || spent["new"] != 350 {
		t.Fatalf("Spent = %v, %v; want 350", spent, err)
	}
}

// CarrySpend reads every key record and leaves a counter that is already under the prefix as it is,
// however often it runs.
func carrySpendMovesNoCounterAlreadyCarried(t *testing.T, store repository.Store) {
	must(t, store.Keys.Upsert(ctx, []repository.KeyUpsert{
		{MeterID: "k1", Prefix: "abc", Status: "active"}, {MeterID: "k2", Prefix: "def", Status: "active"},
	}))
	if _, _, _, err := store.Keys.AdjustSpent(ctx, "k1", "a1", 300); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if read, err := store.Keys.CarrySpend(ctx); err != nil || read != 2 {
			t.Fatalf("CarrySpend = %d, %v; want the 2 key records read", read, err)
		}
	}
	if spent, err := store.Keys.Spent(ctx, []string{"k1", "k2"}); err != nil || spent["k1"] != 300 || spent["k2"] != 0 {
		t.Fatalf("Spent = %v, %v; want k1 300, k2 0", spent, err)
	}
}
