package routing

import (
	"context"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/frappe/pathway/internal/domain"
	"github.com/frappe/pathway/internal/repository/memory"
)

func oneEngine(url string) *memory.Store {
	store := memory.New()
	store.Routes["qwen3-4b"] = []domain.Route{engine(url)}
	return store
}

// A push reaches a pick as late as the TTL, and no later; with none, every pick reads the store.
func TestARouteTableIsKeptForItsTTL(t *testing.T) {
	store := oneEngine("https://old")
	ttl := time.Minute
	svc := serviceOver(store, Options{TableTTL: func() time.Duration { return ttl }})

	pick(t, svc, "")
	store.Routes["qwen3-4b"] = []domain.Route{engine("https://new")}
	if got := pick(t, svc, "").EngineURL(); got != "https://old" {
		t.Errorf("inside the TTL the pick went to %s: the table was read again", got)
	}
	ttl = 0
	if got := pick(t, svc, "").EngineURL(); got != "https://new" {
		t.Errorf("with no TTL the pick went to %s, want the table as pushed", got)
	}
}

// Each pick fills in-flight counts into its own copy of the table; under -race this fails if two
// picks at once share the one held.
func TestPicksAtOnceDoNotShareTheTableHeld(t *testing.T) {
	svc := serviceOver(twoEngines(), Options{TableTTL: fixedTTL(time.Minute)})
	replica := func(requestID string) {
		if _, err := svc.PickReplica(context.Background(), "qwen3-4b", "", requestID); err != nil {
			t.Errorf("PickReplica: %v", err)
		}
	}
	replica("first")
	var picks sync.WaitGroup
	for i := range 8 {
		picks.Go(func() { replica(strconv.Itoa(i)) })
	}
	picks.Wait()
}

// Past the TTL a store that cannot be read is an error, whatever was read before.
func TestAnUnreadableStoreIsNotAnsweredFromATableHeld(t *testing.T) {
	store := oneEngine("https://a")
	svc := serviceOver(store, Options{TableTTL: fixedTTL(time.Millisecond)})
	pick(t, svc, "")

	store.Fail["routes"] = true
	time.Sleep(5 * time.Millisecond)
	if _, err := svc.Pick(context.Background(), Request{Model: "qwen3-4b"}); err == nil {
		t.Error("a pick was served off an expired table with the store down")
	}
}

// A model name is the caller's to make up: one with no placement must leave nothing behind.
func TestAModelWithNoPlacementIsNotHeld(t *testing.T) {
	svc := serviceOver(memory.New(), Options{TableTTL: fixedTTL(time.Minute)})
	if _, err := svc.Pick(context.Background(), Request{Model: "made-up"}); err == nil {
		t.Fatal("a model with no placement was routed")
	}
	if _, held := svc.tables.held.Load("made-up"); held {
		t.Error("an unplaced model's table was kept")
	}
}
