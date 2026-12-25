package admission

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/frappe/pathway/internal/domain"
	"github.com/frappe/pathway/internal/repository"
	"github.com/frappe/pathway/internal/repository/memory"
)

const secret = "gr_test"

func meterID() string { return domain.SHA256Hex(secret) }

func serviceOver(store *memory.Store) *Service {
	repos := store.Repositories()
	return New(repos.Keys, repos.Groups, repos.Limits)
}

// liveKey is an active key in the named groups.
func liveKey(groups string) domain.KeyRecord {
	return domain.KeyRecord{Status: "active", Team: "T-1", KeyPrefix: "abc123", Groups: domain.ModelSet(groups), Budget: 1_000_000_000_000}
}

// The happy path is two hops — key → group — and the whole reason the group is its own record.
func TestIdentifyFollowsKeyToGroup(t *testing.T) {
	store := memory.New()
	store.Keys[meterID()] = liveKey("acme")
	store.Groups["acme"] = domain.GroupRecord{Models: domain.ModelSet("qwen3-4b")}

	id, err := serviceOver(store).Identify(context.Background(), "Bearer "+secret)
	if err != nil {
		t.Fatalf("Identify: %v", err)
	}
	if id.Prefix() != "abc123" {
		t.Errorf("prefix = %q, want abc123 — usage would accrue to the wrong bucket", id.Prefix())
	}
	if !id.Grant.Models["qwen3-4b"] {
		t.Errorf("grant = %v, want the group's model", id.Grant.Models)
	}
}

func TestIdentifyRefusals(t *testing.T) {
	store := memory.New()
	store.Keys[meterID()] = liveKey("")
	svc := serviceOver(store)

	for _, c := range []struct {
		name, header string
		want         int
	}{
		{"no header at all", "", 401},
		{"a bearer with nothing after it", "Bearer ", 401},
		{"a key that was never pushed", "Bearer nope", 401},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := svc.Identify(context.Background(), c.header)
			assertStatus(t, err, c.want)
		})
	}
}

// A store that cannot be read is a 503, never a 401: answering "unknown api key" would send the
// caller to rotate a credential that was fine.
func TestAnUnreadableStoreIsNotAnAuthFailure(t *testing.T) {
	store := memory.New()
	store.Keys[meterID()] = liveKey("")
	store.Fail["keys"] = true

	_, err := serviceOver(store).Identify(context.Background(), "Bearer "+secret)
	assertStatus(t, err, 503)
}

// A key with no group and no allow of its own reaches nothing: there is nothing to fall back
// to, and inventing a grant would be the difference between failing closed and failing open.
func TestAKeyWithNoGrantReachesNothing(t *testing.T) {
	store := memory.New()
	store.Keys[meterID()] = liveKey("")
	store.Groups["acme"] = domain.GroupRecord{Models: domain.ModelSet("qwen3-4b")}

	id, err := serviceOver(store).Identify(context.Background(), "Bearer "+secret)
	if err != nil {
		t.Fatalf("Identify: %v", err)
	}
	assertStatus(t, serviceOver(store).Authorize(id, "qwen3-4b"), 403)
}

// Order matters: a revoked key is 401 even when it is also over budget, because the key is the
// thing that is wrong.
func TestAuthorizeChecksTheCredentialBeforeTheBudget(t *testing.T) {
	store := memory.New()
	rec := liveKey("acme")
	rec.Status, rec.Limited = "revoked", true
	store.Keys[meterID()] = rec
	store.Groups["acme"] = domain.GroupRecord{Models: domain.ModelSet("qwen3-4b")}

	svc := serviceOver(store)
	id, err := svc.Identify(context.Background(), "Bearer "+secret)
	if err != nil {
		t.Fatalf("Identify: %v", err)
	}
	assertStatus(t, svc.Authorize(id, "qwen3-4b"), 401)
}

func TestAuthorizeGates(t *testing.T) {
	limited := liveKey("acme")
	limited.Limited = true
	denied := liveKey("acme")
	denied.Deny = domain.ModelSet("qwen3-4b")
	allowed := liveKey("acme")
	allowed.Allow = domain.ModelSet("extra")
	for _, c := range []struct {
		name  string
		rec   domain.KeyRecord
		model string
		want  int
	}{
		{"out of credit", limited, "qwen3-4b", 402},
		{"model the group does not grant", liveKey("acme"), "secret-model", 403},
		{"deny beats the group's grant", denied, "qwen3-4b", 403},
		{"granted", liveKey("acme"), "qwen3-4b", 0},
		{"the key's own allow, on top of the group", allowed, "extra", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			store := memory.New()
			store.Keys[meterID()] = c.rec
			store.Groups["acme"] = domain.GroupRecord{Models: domain.ModelSet("qwen3-4b")}

			svc := serviceOver(store)
			id, err := svc.Identify(context.Background(), "Bearer "+secret)
			if err != nil {
				t.Fatalf("Identify: %v", err)
			}
			assertStatus(t, svc.Authorize(id, c.model), c.want)
		})
	}
}

// assertStatus checks the refusal status, with want 0 meaning "should have been admitted".
func assertStatus(t *testing.T, err error, want int) {
	t.Helper()
	if want == 0 {
		if err != nil {
			t.Fatalf("refused with %v, want admitted", err)
		}
		return
	}
	var denial domain.Denial
	if !errors.As(err, &denial) {
		t.Fatalf("err = %v, want a Denial with status %d", err, want)
	}
	if denial.Status != want {
		t.Errorf("status = %d (%s), want %d", denial.Status, denial.Reason, want)
	}
}

// Membership is a list, and the grant is the union of it. A model from either group admits, and
// the key's own Deny still beats both.
func TestIdentifyUnionsEveryGroupTheKeyIsIn(t *testing.T) {
	store := memory.New()
	rec := liveKey("acme,beta")
	rec.Deny = domain.ModelSet("secret-model")
	store.Keys[meterID()] = rec
	store.Groups["acme"] = domain.GroupRecord{Models: domain.ModelSet("qwen3-4b")}
	store.Groups["beta"] = domain.GroupRecord{Models: domain.ModelSet("qwen3-35b,secret-model")}

	svc := serviceOver(store)
	id, err := svc.Identify(context.Background(), "Bearer "+secret)
	if err != nil {
		t.Fatalf("Identify: %v", err)
	}
	for _, model := range []string{"qwen3-4b", "qwen3-35b"} {
		if err := svc.Authorize(id, model); err != nil {
			t.Errorf("Authorize(%q) = %v, want admitted", model, err)
		}
	}
	if err := svc.Authorize(id, "secret-model"); err == nil {
		t.Error("deny lost to a second group's grant")
	}
}

// The union must not write into the record the store handed back, or reading a group would edit it.
func TestIdentifyDoesNotMutateTheStoredGroup(t *testing.T) {
	store := memory.New()
	store.Keys[meterID()] = liveKey("acme,beta")
	store.Groups["acme"] = domain.GroupRecord{Models: domain.ModelSet("qwen3-4b")}
	store.Groups["beta"] = domain.GroupRecord{Models: domain.ModelSet("qwen3-35b")}

	if _, err := serviceOver(store).Identify(context.Background(), "Bearer "+secret); err != nil {
		t.Fatalf("Identify: %v", err)
	}
	if len(store.Groups["acme"].Models) != 1 {
		t.Errorf("group acme now grants %v — the union aliased the store's map", store.Groups["acme"].Models)
	}
}

// forgetful answers every credential without its groups, as a store that split a group list
// differently from domain.ModelSet would.
type forgetful struct{ repository.Keys }

func (f forgetful) Resolve(ctx context.Context, meterID string) (repository.Holder, bool, error) {
	holder, found, err := f.Keys.Resolve(ctx, meterID)
	holder.Groups = nil
	return holder, found, err
}

// The key record says which groups; reading them beside the key only saves round trips. One the
// store did not read is read on its own, never taken for a group that grants nothing.
func TestAGroupTheStoreDidNotReadIsReadOnItsOwn(t *testing.T) {
	store := memory.New()
	store.Keys[meterID()] = liveKey("acme")
	store.Groups["acme"] = domain.GroupRecord{Models: domain.ModelSet("qwen3-4b")}
	repos := store.Repositories()
	svc := New(forgetful{repos.Keys}, repos.Groups, repos.Limits)

	id, err := svc.Identify(context.Background(), "Bearer "+secret)
	if err != nil {
		t.Fatalf("Identify: %v", err)
	}
	if err := svc.Authorize(id, "qwen3-4b"); err != nil {
		t.Errorf("Authorize = %v, want the group read on its own to admit", err)
	}
}

// An ungrouped key reaches nothing but its own Allow, so the group store is never touched — a
// failing one proves the read did not happen.
func TestIdentifySkipsTheGroupStoreWhenUngrouped(t *testing.T) {
	store := memory.New()
	rec := liveKey("")
	rec.Allow = domain.ModelSet("qwen3-4b")
	store.Keys[meterID()] = rec
	store.Fail["groups"] = true

	id, err := serviceOver(store).Identify(context.Background(), "Bearer "+secret)
	if err != nil {
		t.Fatalf("Identify: %v", err)
	}
	if err := serviceOver(store).Authorize(id, "qwen3-4b"); err != nil {
		t.Errorf("Authorize = %v, want their own Allow to admit", err)
	}
}

// Rate limits are the team's, counted per model: a second key of the same team draws on the same
// window, and another model has its own.
func TestAdmitCountsUnderTheTeamAndModel(t *testing.T) {
	store := memory.New()
	rec := liveKey("acme")
	rec.Limits = []domain.Limit{{Metric: domain.LimitRequests, Window: "1m", Value: 1}}
	store.Keys[meterID()] = rec
	svc := serviceOver(store)
	id, err := svc.Identify(context.Background(), "Bearer "+secret)
	if err != nil {
		t.Fatalf("Identify: %v", err)
	}
	if err := svc.Admit(context.Background(), id, "qwen3-4b"); err != nil {
		t.Fatalf("first = %v, want admitted", err)
	}
	assertStatus(t, svc.Admit(context.Background(), id, "qwen3-4b"), 429)
	if err := svc.Admit(context.Background(), id, "other"); err != nil {
		t.Errorf("another model = %v, want its own window", err)
	}
	for counter := range store.Limits {
		if !strings.HasPrefix(counter, "team:"+rec.Team+":") {
			t.Errorf("counter %q is not under the team", counter)
		}
	}
}

// The team's cap counts on one model: its keys draw on one count there, another model has its own,
// and a session counted closed frees its slot.
func TestATeamAtItsSessionCapOnAModelIsRefusedUntilOneCloses(t *testing.T) {
	svc := serviceOver(memory.New())
	capped := []domain.Limit{{Metric: domain.LimitSessions, Value: 2, Model: "luna"}}
	one := Identity{Key: domain.KeyRecord{Team: "T-1", KeyPrefix: "abc123", Limits: capped}}
	other := Identity{Key: domain.KeyRecord{Team: "T-1", KeyPrefix: "def456", Limits: capped}}

	closed, err := svc.OpenSession(one, "luna")
	if err != nil {
		t.Fatalf("first session: %v", err)
	}
	if _, err := svc.OpenSession(other, "luna"); err != nil {
		t.Fatalf("second session, on the team's other key: %v", err)
	}
	var denial domain.Denial
	if _, err := svc.OpenSession(one, "luna"); !errors.As(err, &denial) || denial.Status != 429 || denial.RetryAfter != 0 ||
		!strings.Contains(denial.Reason, "2 open at once on luna") {
		t.Fatalf("third session: err = %v, want a 429 naming the cap and the model, and no Retry-After", err)
	}
	if _, err := svc.OpenSession(one, "other"); err != nil {
		t.Fatalf("a session on a model the cap does not name: %v", err)
	}
	if _, err := svc.OpenSession(Identity{Key: domain.KeyRecord{Team: "T-2", Limits: capped}}, "luna"); err != nil {
		t.Fatalf("another team's session: %v", err)
	}

	closed()
	if _, err := svc.OpenSession(other, "luna"); err != nil {
		t.Fatalf("a session after one closed: %v", err)
	}
}

// A key's own cap counts every model together, and a refused session is counted nowhere.
func TestAKeysOwnSessionCapCountsEveryModelTogether(t *testing.T) {
	svc := serviceOver(memory.New())
	id := Identity{Key: domain.KeyRecord{Team: "T-1", KeyPrefix: "abc123", KeyLimits: []domain.Limit{{Metric: domain.LimitSessions, Value: 1}}}}
	closed, err := svc.OpenSession(id, "luna")
	if err != nil {
		t.Fatalf("first session: %v", err)
	}
	for range 2 {
		if _, err := svc.OpenSession(id, "other"); err == nil {
			t.Fatal("a second session on another model passed the key's cap of 1")
		}
	}
	closed()
	if len(svc.sessions) != 0 {
		t.Fatalf("sessions left counted = %v, want none", svc.sessions)
	}
}

// A holder with no cap is counted all the same, so a cap pushed later holds against what is open.
func TestACapPushedLaterCountsTheSessionsAlreadyOpen(t *testing.T) {
	svc := serviceOver(memory.New())
	uncapped := Identity{Key: domain.KeyRecord{Team: "T-1"}}
	for range 3 {
		if _, err := svc.OpenSession(uncapped, "luna"); err != nil {
			t.Fatalf("a team with no cap was refused: %v", err)
		}
	}
	capped := Identity{Key: domain.KeyRecord{Team: "T-1", Limits: []domain.Limit{{Metric: domain.LimitSessions, Value: 3}}}}
	if _, err := svc.OpenSession(capped, "luna"); err == nil {
		t.Fatal("a fourth session passed a cap of 3 pushed with three already open")
	}
}
