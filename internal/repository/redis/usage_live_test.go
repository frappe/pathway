//go:build live

package redis

import (
	"context"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/frappe/pathway/internal/domain"
	"github.com/frappe/pathway/internal/repository"
)

// todays is where an accrual for prefix lands today.
func todays(prefix string) string { return repository.UsageBucket(prefix, time.Now()) }

// flatten is every counter of one drain, whatever its key and day.
func flatten(keys map[string]map[string]map[string]string) []map[string]string {
	var out []map[string]string
	for _, days := range keys {
		for _, fields := range days {
			out = append(out, fields)
		}
	}
	return out
}

func liveAccrual(prefix, key string, cost int64) repository.Accrual {
	return repository.Accrual{
		ID: domain.NewRequestID(), Prefix: prefix, Key: key, Cost: cost, Budget: 1_000,
		Fields: map[string]int64{"request_count": 1, "completion_tokens": 10, "cost": cost},
	}
}

// The script lands counters, cost and spend in one call, and a push afterwards leaves spent alone.
func TestAccrueAgainstRealRedis(t *testing.T) {
	client, state := liveStore(t)
	ctx := context.Background()
	bucket := domain.BucketOf("aa")
	push := repository.StatePush{Keys: map[string]repository.KeyBucket{bucket: {
		Hash: "kh", Records: []repository.KeyUpsert{{MeterID: "aa", Prefix: "abc", Status: "active", Budget: 1_000}},
	}}}
	if _, err := state.Apply(ctx, push); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	usage := client.Store().Usage
	for i := 0; i < 2; i++ {
		if err := usage.Accrue(ctx, liveAccrual("abc", "aa", 250)); err != nil {
			t.Fatalf("Accrue: %v", err)
		}
	}
	// No key pushed: counters land, no record is invented.
	if err := usage.Accrue(ctx, liveAccrual("xyz", "ghost", 5)); err != nil {
		t.Fatalf("Accrue: %v", err)
	}
	if n, _ := client.rdb.Exists(ctx, "key:ghost").Result(); n != 0 {
		t.Error("a key record was fabricated")
	}

	h, _ := client.rdb.HGetAll(ctx, "usage:"+todays("abc")).Result()
	for field, want := range map[string]string{
		"request_count": "2", "completion_tokens": "20", "cost": "500", "key_spent": "500", "key_balance": "500",
	} {
		if h[field] != want {
			t.Errorf("usage:abc %s = %q, want %q", field, h[field], want)
		}
	}
	holder, _, err := client.Store().Keys.Resolve(ctx, "aa")
	if rec := holder.Key; err != nil || rec.Budget != 1_000 || rec.Spent != 500 {
		t.Errorf("Resolve = %+v, %v; want budget 1000, spent 500", rec, err)
	}

	if _, err := state.Apply(ctx, push); err != nil {
		t.Fatalf("Apply again: %v", err)
	}
	if holder, _, _ = client.Store().Keys.Resolve(ctx, "aa"); holder.Key.Spent != 500 {
		t.Errorf("a push moved spent to %d", holder.Key.Spent)
	}
}

// Spend counts under this month's field: an earlier month's counter and the lifetime `spent` of
// older gateways read as nothing, and an accrue moves only this month's.
func TestSpentIsThisMonthsOnRealRedis(t *testing.T) {
	client, state := liveStore(t)
	ctx := context.Background()
	client.rdb.HSet(ctx, "key:aa", "spent", "900", "spent:2000-01", "800")
	bucket := domain.BucketOf("aa")
	push := repository.StatePush{Keys: map[string]repository.KeyBucket{bucket: {
		Hash: "kh", Records: []repository.KeyUpsert{{MeterID: "aa", Prefix: "abc", Status: "active", Budget: 1_000}},
	}}}
	if _, err := state.Apply(ctx, push); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if holder, _, _ := client.Store().Keys.Resolve(ctx, "aa"); holder.Key.Spent != 0 {
		t.Errorf("a new month reads spent %d, want 0", holder.Key.Spent)
	}

	if err := client.Store().Usage.Accrue(ctx, liveAccrual("abc", "aa", 250)); err != nil {
		t.Fatalf("Accrue: %v", err)
	}
	if got := client.rdb.HGet(ctx, "key:aa", spentFieldFor(domain.WindowMonth, time.Now())).Val(); got != "250" {
		t.Errorf("this month's spent = %q, want 250", got)
	}
	if got := client.rdb.HGet(ctx, "key:aa", "spent:2000-01").Val(); got != "800" {
		t.Errorf("an old month's counter moved to %q", got)
	}
}

// A nano-USD total past 14 digits must survive the trip through Lua unrounded.
func TestAccrueKeepsBigTotalsExact(t *testing.T) {
	client, _ := liveStore(t)
	ctx := context.Background()
	client.rdb.HSet(ctx, "key:aa", spentFieldFor(domain.WindowMonth, time.Now()), "123456789012345678")
	a := liveAccrual("abc", "aa", 1)
	a.Budget = 223456789012345678
	if err := client.Store().Usage.Accrue(ctx, a); err != nil {
		t.Fatalf("Accrue: %v", err)
	}
	h, _ := client.rdb.HGetAll(ctx, "usage:"+todays("abc")).Result()
	if h["key_spent"] != "123456789012345679" || h["key_balance"] != "99999999999999999" {
		t.Errorf("key_spent = %q key_balance = %q", h["key_spent"], h["key_balance"])
	}
}

// A drain racing accrues sees each request whole: a snapshot with N requests carries N costs.
func TestADrainNeverSplitsARequestFromItsCostOnRealRedis(t *testing.T) {
	client, _ := liveStore(t)
	ctx := context.Background()
	client.rdb.HSet(ctx, "key:aa", "status", "active")
	usage := client.Store().Usage

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				_ = usage.Accrue(ctx, liveAccrual("abc", "GU-1", 3))
			}
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	var requests, cost int64
	drains := 0
	check := func() {
		drains++
		drained, err := usage.Drain(ctx, "d"+strconv.Itoa(drains), nil)
		if err != nil {
			t.Fatalf("Drain: %v", err)
		}
		acks := repository.Acks{}
		for id, keys := range drained {
			acks[id] = map[string][]string{}
			for prefix, days := range keys {
				for day := range days {
					acks[id][prefix] = append(acks[id][prefix], day)
				}
			}
		}
		if _, err := usage.Ack(ctx, acks, time.Hour); err != nil {
			t.Fatalf("Ack: %v", err)
		}
		for _, fields := range flatten(drained["d"+strconv.Itoa(drains)]) {
			n, _ := strconv.ParseInt(fields["request_count"], 10, 64)
			c, _ := strconv.ParseInt(fields["cost"], 10, 64)
			if c != n*3 {
				t.Errorf("drained %d requests with cost %d", n, c)
			}
			requests, cost = requests+n, cost+c
		}
	}
	for {
		select {
		case <-done:
			check()
			if requests != 400 || cost != 1200 {
				t.Errorf("requests = %d cost = %d", requests, cost)
			}
			return
		default:
			check()
		}
	}
}

// A drain sets counters aside rather than deleting them: an unacked key is answered again under
// its own id beside the next drain, an acked one is kept with a TTL, and keys narrows both.
func TestAnUnackedKeyIsResentOnRealRedis(t *testing.T) {
	client, _ := liveStore(t)
	ctx := context.Background()
	usage := client.Store().Usage
	_ = usage.Accrue(ctx, liveAccrual("bad", "", 3))
	_ = usage.Accrue(ctx, liveAccrual("good", "", 3))

	first, err := usage.Drain(ctx, "d1", nil)
	if err != nil || len(first["d1"]) != 2 {
		t.Fatalf("first = %+v, %v", first, err)
	}
	today := domain.DayOf(time.Now())
	if n, err := usage.Ack(ctx, repository.Acks{"d1": {"good": {today}, "stray": {""}}, "d0": {"bad": {today}}}, time.Hour); err != nil || n != 1 {
		t.Fatalf("Ack = %d, %v; want only d1:good", n, err)
	}
	if ttl := client.rdb.TTL(ctx, "drained:d1:"+todays("good")).Val(); ttl <= 0 || ttl > time.Hour {
		t.Errorf("acked counter ttl = %v, want kept up to an hour", ttl)
	}
	if ttl := client.rdb.TTL(ctx, "drained:d1:"+todays("bad")).Val(); ttl != -1 {
		t.Errorf("unacked counter ttl = %v, want none", ttl)
	}
	_ = usage.Accrue(ctx, liveAccrual("bad", "", 3))
	_ = usage.Accrue(ctx, liveAccrual("good", "", 3))
	second, _ := usage.Drain(ctx, "d2", []string{"good"})
	if len(second) != 1 || second["d2"]["good"][today]["request_count"] != "1" {
		t.Errorf("good alone = %+v, want only d2:good", second)
	}
	third, _ := usage.Drain(ctx, "d3", nil)
	if third["d1"]["bad"][today]["request_count"] != "1" || third["d3"]["bad"][today]["request_count"] != "1" || third["d2"]["good"] == nil {
		t.Errorf("third = %+v, want d1:bad resent, d2:good still waiting, d3:bad new", third)
	}
	if empty, _ := client.Store().Usage.Drain(ctx, "d4", []string{"nobody"}); len(empty) != 0 {
		t.Errorf("nobody = %+v", empty)
	}
}

// A drain past one pipeline chunk sets every bucket aside and answers each once; the next drain
// answers them all under the first id and nothing new.
func TestADrainPastOneChunkLandsEveryBucketOnRealRedis(t *testing.T) {
	client, _ := liveStore(t)
	ctx := context.Background()
	usage := client.Store().Usage
	const n = 2*pipelineChunk + 7
	for i := 0; i < n; i++ {
		if err := usage.Accrue(ctx, liveAccrual("k"+strconv.Itoa(i), "", 1)); err != nil {
			t.Fatalf("Accrue: %v", err)
		}
	}
	drained, err := usage.Drain(ctx, "d1", nil)
	if err != nil || len(drained["d1"]) != n {
		t.Fatalf("drained %d keys, %v; want %d", len(drained["d1"]), err, n)
	}
	if left := client.rdb.Keys(ctx, "usage:*").Val(); len(left) != 0 {
		t.Errorf("%d buckets left live after the drain", len(left))
	}
	again, err := usage.Drain(ctx, "d2", nil)
	if err != nil || len(again["d1"]) != n || len(again["d2"]) != 0 {
		t.Errorf("the next drain = %d under d1 and %d under d2, %v; want %d and none", len(again["d1"]), len(again["d2"]), err, n)
	}
}

// Spent is what Accrue counted on each key this month, by the id the control plane pushed it
// under, after any correction — the figure a cap check reads, and the one the gate reads. A key
// never pushed is left out, a pushed key never served reads 0, last month's field is not this one's.
func TestSpentIsWhatAccrueCountedOnRealRedis(t *testing.T) {
	client, state := liveStore(t)
	ctx := context.Background()
	push := repository.StatePush{Keys: map[string]repository.KeyBucket{domain.BucketOf("aa"): {
		Hash: "kh", Records: []repository.KeyUpsert{
			{MeterID: "aa", Prefix: "abc", Status: "active", Budget: 1_000},
			{MeterID: "bb", Prefix: "def", Status: "active", Budget: 1_000},
		},
	}}}
	if _, err := state.Apply(ctx, push); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	keys, usage := client.Store().Keys, client.Store().Usage
	for _, a := range []repository.Accrual{liveAccrual("abc", "aa", 250), liveAccrual("abc", "aa", 250), liveAccrual("xyz", "ghost", 5)} {
		if err := usage.Accrue(ctx, a); err != nil {
			t.Fatalf("Accrue: %v", err)
		}
	}
	client.rdb.HSet(ctx, "key:aa", "spent:2000-01", "800")

	spent, err := keys.Spent(ctx, []string{"aa", "bb", "ghost"})
	if err != nil || len(spent) != 2 || spent["aa"] != 500 || spent["bb"] != 0 {
		t.Fatalf("Spent = %v, %v; want aa 500, bb 0, ghost absent", spent, err)
	}
	if holder, _, _ := keys.Resolve(ctx, "aa"); holder.Key.Spent != spent["aa"] {
		t.Errorf("the gate reads %d, the check %d", holder.Key.Spent, spent["aa"])
	}
	if _, _, _, err := keys.AdjustSpent(ctx, "aa", "CD-1", -100); err != nil {
		t.Fatal(err)
	}
	if spent, _ = keys.Spent(ctx, []string{"aa"}); spent["aa"] != 400 {
		t.Errorf("after a correction Spent = %v, want aa 400", spent)
	}
}

// A spend adjustment applies once per id and never invents a key.
func TestAdjustSpentOnRealRedis(t *testing.T) {
	client, _ := liveStore(t)
	ctx := context.Background()
	client.rdb.HSet(ctx, "key:aa", spentFieldFor(domain.WindowMonth, time.Now()), "3000")
	keys := client.Store().Keys

	if spent, applied, found, err := keys.AdjustSpent(ctx, "aa", "CD-1", -1000); spent != 2000 || !applied || !found || err != nil {
		t.Fatalf("first = %d %v %v %v", spent, applied, found, err)
	}
	if spent, applied, _, _ := keys.AdjustSpent(ctx, "aa", "CD-1", -1000); spent != 2000 || applied {
		t.Errorf("retry = %d %v", spent, applied)
	}
	if _, _, found, _ := keys.AdjustSpent(ctx, "ghost", "CD-2", 5); found {
		t.Error("a key was invented")
	}
	if client.rdb.Exists(ctx, "key:ghost").Val() != 0 {
		t.Error("key:ghost was created")
	}
}

// A replay lands like an accrue, once per request id: the second replay of the same id moves nothing.
func TestReplayLandsOncePerRequestAgainstRealRedis(t *testing.T) {
	client, state := liveStore(t)
	ctx := context.Background()
	bucket := domain.BucketOf("aa")
	push := repository.StatePush{Keys: map[string]repository.KeyBucket{bucket: {
		Hash: "kh", Records: []repository.KeyUpsert{{MeterID: "aa", Prefix: "abc", Status: "active", Budget: 1_000}},
	}}}
	if _, err := state.Apply(ctx, push); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	usage := client.Store().Usage
	if err := client.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	accrual := liveAccrual("replayed", "aa", 250)
	accrual.ID = "rid-live-1"
	for i, want := range []bool{true, false} {
		landed, err := usage.Replay(ctx, accrual)
		if err != nil || landed != want {
			t.Fatalf("replay %d = %v, %v; want %v", i, landed, err, want)
		}
	}
	h, _ := client.rdb.HGetAll(ctx, "usage:"+todays("replayed")).Result()
	if h["request_count"] != "1" || h["key_spent"] != "250" {
		t.Errorf("usage:replayed = %v, want one request and 250 spent", h)
	}
	if ttl, _ := client.rdb.TTL(ctx, "accrued:rid-live-1").Result(); ttl <= 0 {
		t.Errorf("marker ttl = %v, want a week", ttl)
	}
}

// A key capped for life lands and reads its spend under spent:total whatever the month: a push
// naming the window moves the key off the month's field, and a push dropping it moves it back.
func TestATotalKeySpendsUnderOneField(t *testing.T) {
	client, state := liveStore(t)
	ctx := context.Background()
	client.rdb.HSet(ctx, "key:aa", "spent:2000-01", "800", "spent:total", "900")
	bucket := domain.BucketOf("aa")
	push := func(window string) {
		t.Helper()
		if _, err := state.Apply(ctx, repository.StatePush{Keys: map[string]repository.KeyBucket{bucket: {
			Hash: "kh-" + window, Records: []repository.KeyUpsert{{
				MeterID: "aa", Prefix: "abc", Status: "active", Budget: 1_000, BudgetWindow: window,
			}},
		}}}); err != nil {
			t.Fatalf("Apply: %v", err)
		}
	}
	push(domain.WindowTotal)
	if holder, _, _ := client.Store().Keys.Resolve(ctx, "aa"); holder.Key.Spent != 900 || holder.Key.BudgetWindow != "total" {
		t.Errorf("Resolve = spent %d window %q, want 900 total", holder.Key.Spent, holder.Key.BudgetWindow)
	}
	if err := client.Store().Usage.Accrue(ctx, liveAccrual("abc", "aa", 250)); err != nil {
		t.Fatalf("Accrue: %v", err)
	}
	if got := client.rdb.HGet(ctx, "key:aa", "spent:total").Val(); got != "1150" {
		t.Errorf("spent:total = %q, want 1150", got)
	}
	if client.rdb.HExists(ctx, "key:aa", spentFieldFor(domain.WindowMonth, time.Now())).Val() {
		t.Error("a total key moved this month's field")
	}
	if spent, _ := client.Store().Keys.Spent(ctx, []string{"aa"}); spent["aa"] != 1150 {
		t.Errorf("Spent = %v, want aa 1150", spent)
	}
	if got, _, _, _ := client.Store().Keys.AdjustSpent(ctx, "aa", "a1", -50); got != 1100 {
		t.Errorf("AdjustSpent = %d, want 1100", got)
	}
	h, _ := client.rdb.HGetAll(ctx, "usage:"+todays("abc")).Result()
	if h["key_spent"] != "1150" || h["key_balance"] != "-150" {
		t.Errorf("drain view = spent %q balance %q, want 1150 and -150", h["key_spent"], h["key_balance"])
	}
	push("")
	if holder, _, _ := client.Store().Keys.Resolve(ctx, "aa"); holder.Key.Spent != 0 || holder.Key.BudgetWindow != "" {
		t.Errorf("after the window was dropped: spent %d window %q, want 0 and blank", holder.Key.Spent, holder.Key.BudgetWindow)
	}
}

// A build from before spend:<key prefix> counted on the key record. That counter still gates the
// key, a charge lands in both, the carry_spend patch raises the prefix's record and lowers nothing, and the
// key then keeps its spend when it comes back under a new id.
func TestSpendOnAKeyRecordIsCarriedToItsPrefix(t *testing.T) {
	client, state := liveStore(t)
	ctx := context.Background()
	push := func(id string) {
		t.Helper()
		buckets := map[string]repository.KeyBucket{domain.BucketOf("aa"): {}}
		buckets[domain.BucketOf(id)] = repository.KeyBucket{Hash: "kh-" + id, Records: []repository.KeyUpsert{{
			MeterID: id, Prefix: "abc", Status: "active", Budget: 1_000, BudgetWindow: domain.WindowTotal,
		}}}
		if _, err := state.Apply(ctx, repository.StatePush{Keys: buckets}); err != nil {
			t.Fatalf("Apply: %v", err)
		}
	}
	spentOf := func(id string) int64 {
		t.Helper()
		holder, _, err := client.Store().Keys.Resolve(ctx, id)
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		return holder.Key.Spent
	}
	push("aa")
	client.rdb.HSet(ctx, "key:aa", "spent:total", "900", "spent:2000-01", "60")
	client.rdb.HSet(ctx, "spend:abc", "spent:2000-01", "70")
	if spent := spentOf("aa"); spent != 900 {
		t.Fatalf("a counter on the key record alone reads %d, want 900", spent)
	}

	if err := client.Store().Usage.Accrue(ctx, liveAccrual("abc", "aa", 50)); err != nil {
		t.Fatalf("Accrue: %v", err)
	}
	own, carried := client.rdb.HGet(ctx, "key:aa", "spent:total").Val(), client.rdb.HGet(ctx, "spend:abc", "spent:total").Val()
	if own != "950" || carried != "50" || spentOf("aa") != 950 {
		t.Fatalf("after a charge: key record %q, spend record %q, read %d; want 950, 50, 950", own, carried, spentOf("aa"))
	}

	for range 2 {
		want := []string{"spend carried under the key prefix for 1 keys"}
		if done, err := client.Store().Migrate(ctx); err != nil || !slices.Equal(done, want) {
			t.Fatalf("Migrate = %q, %v; want %q", done, err, want)
		}
	}
	if h := client.rdb.HGetAll(ctx, "spend:abc").Val(); h["spent:total"] != "950" || h["spent:2000-01"] != "70" {
		t.Fatalf("carried = %v, want total 950 and the month left at 70", h)
	}

	push("bb")
	if client.rdb.Exists(ctx, "key:aa").Val() != 0 || spentOf("bb") != 950 {
		t.Fatalf("under its new id the key reads %d, want the 950 it spent", spentOf("bb"))
	}

	// The record goes in one push and the key comes back in a later one: its spend was kept.
	gone := repository.StatePush{Keys: map[string]repository.KeyBucket{domain.BucketOf("bb"): {}}}
	if _, err := state.Apply(ctx, gone); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	push("cc")
	if client.rdb.Exists(ctx, "key:bb").Val() != 0 || spentOf("cc") != 950 {
		t.Fatalf("back in a later push the key reads %d, want the 950 it spent", spentOf("cc"))
	}
}
