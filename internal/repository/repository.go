// Package repository declares what the services need out of storage, and nothing about how it is
// stored. Every method takes and returns domain types or plain Go values — no Redis vocabulary
// crosses this line, which is what lets the whole store be replaced by a new folder beside redis/.
package repository

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/frappe/pathway/internal/domain"
)

// Keys holds credentials and the policy behind each: what it may call, where, how fast, and the
// cap it spends against.
type Keys interface {
	// Resolve reads a credential and what stands behind it in one step: the key, its team's
	// record when the store holds one, and each group it is in. found=false for a key that was
	// never pushed.
	Resolve(ctx context.Context, meterID string) (holder Holder, found bool, err error)
	Upsert(ctx context.Context, records []KeyUpsert) error
	Delete(ctx context.Context, ids []string) (int, error)
	// AdjustSpent moves a key's spend for the current month by delta nano-USD, once per id: a
	// repeated id answers the current spend with applied=false. found=false when the key is not here.
	AdjustSpent(ctx context.Context, meterID, id string, delta int64) (spent int64, applied, found bool, err error)
	// Spent answers each id's spend this month in nano-USD, ids the store does not hold left out:
	// the control plane's figure for a cap check, off the counter the cap is gated on.
	Spent(ctx context.Context, ids []string) (map[string]int64, error)
}

// Holder is a credential and what stands behind it, as the store read them.
type Holder struct {
	Key domain.KeyRecord
	// Team is the record of the team the key names; nil when the store holds none, which is a
	// key pushed with its team's fields on it, from before teams were pushed.
	Team *domain.TeamRecord
	// Groups is each group the key lists, by name. One never pushed is here as the zero value.
	Groups map[string]domain.GroupRecord
}

// Groups holds what a Model Group grants everyone in it.
type Groups interface {
	// Get answers the zero value for a group that was never pushed, so a key pointing at one falls
	// back to its own Allow list instead of erroring.
	Get(ctx context.Context, name string) (domain.GroupRecord, error)
	Upsert(ctx context.Context, records []GroupUpsert) error
}

// Routes is the model → placements table the control plane pushes.
type Routes interface {
	Get(ctx context.Context, model string) ([]domain.Route, error)
	// Tables is the table of each of these models that has a placement, in one read.
	Tables(ctx context.Context, models []string) (map[string][]domain.Route, error)
	// Models lists every model with at least one placement, deduped and sorted.
	Models(ctx context.Context) ([]string, error)
	Replace(ctx context.Context, model string, routes []domain.Route) error
	DeleteModels(ctx context.Context, models []string) error
}

// Sessions is the affinity pin: a caller keeps its engine so its prefix cache stays warm.
type Sessions interface {
	Pin(ctx context.Context, session, engineURL string, ttl time.Duration) error
}

// InFlight counts what is running on each engine right now. Gateway-local: the control plane has
// no view of it.
type InFlight interface {
	// Counts answers one number per engine, in the order given. A store failure returns an error
	// and the caller degrades to taking the first healthy route rather than refusing the request.
	Counts(ctx context.Context, engineURLs []string) ([]int, error)
	// PickState is everything an engine pick reads, in one round trip. A blank session has no pin.
	PickState(ctx context.Context, session string, engineURLs []string) (PickState, error)
	Claim(ctx context.Context, engineURL, requestID string) error
	Release(ctx context.Context, engineURL, requestID string) error
}

// PickState is the session's pinned engine ("" for none) and, per engine in the order asked, what
// is running on it and how often it has failed in a row.
type PickState struct {
	Sticky   string
	InFlight []int
	Failures []int
}

// Health is the consecutive-failure count behind passive ejection, read with InFlight.PickState.
type Health interface {
	RecordFailure(ctx context.Context, target string) error
	RecordSuccess(ctx context.Context, target string) error
}

// ProviderKeys counts what each vendor credential answered, by the id the control plane pushed it
// under, since the control plane last took the counts.
type ProviderKeys interface {
	// Count lands one attempt on one key: the upstream's status, or 0 when the hop produced none.
	Count(ctx context.Context, id string, status int) error
	// Take answers one record per id, zero for a key that never answered, and clears each in the
	// same step: the next Take starts from zero, and no attempt lands between the read and the clear.
	Take(ctx context.Context, ids []string) (map[string]domain.KeyStats, error)
}

// Limits counts what a key has used inside each limit's current window. now picks the window:
// the caller's clock decides it, so a test can move it.
type Limits interface {
	// Admit checks every holder's every limit and, only when all have room, counts the request on
	// the request limits — one atomic step, so two requests cannot both take the last slot. → the
	// limits already spent, each with its holder; none when admitted.
	Admit(ctx context.Context, holders []domain.Holder, now time.Time) ([]domain.Over, error)
	// Debit adds tokens to the current window of each holder's token limits. A window taken to
	// twice its ceiling spends the next one too: that one starts at its ceiling.
	Debit(ctx context.Context, holders []domain.Holder, tokens int64, now time.Time) error
}

// Usage accrues token counters per API key prefix. The field names are the service's business —
// this only adds numbers to them.
type Usage interface {
	// Accrue lands one request in one atomic step — its counters, its cost, and the key's
	// spend — so a drain never sees half a request, and never a counter without its cost. Once
	// per ID: the same request sent again (a resend after a lost reply) moves nothing.
	Accrue(ctx context.Context, accrual Accrual) error
	// Drain sets live counters aside under newID — every one, or only these prefixes' when keys is
	// non-empty — and answers every counter not yet acknowledged, old drains included, so one the
	// control plane failed to record comes back under its own id. Nothing is deleted here.
	Drain(ctx context.Context, newID string, keys []string) (Drains, error)
	// Ack marks (drain id → prefix → days) recorded: each is kept for retention, then expires. A
	// counter that is not unacknowledged is a no-op. → how many moved.
	Ack(ctx context.Context, acks Acks, retention time.Duration) (int, error)
	// Replay is Accrue for the spool, which counts what it lands: a line whose ID already landed
	// (its first write did, or a pass crashed after it) moves nothing. → whether it landed now.
	Replay(ctx context.Context, accrual Accrual) (bool, error)
}

// Drains is drain id → key prefix → day → counters, as the control plane receives them. The day
// is the UTC day the requests were served, "2006-01-02" (the bucket's, UsageBucket); "" is a
// counter from before this store bucketed by day, which the control plane lands on the day it pulls.
type Drains map[string]map[string]map[string]map[string]string

// Put files one drained counter under its drain, prefix and day.
func (d Drains) Put(id, prefix, day string, counters map[string]string) {
	if d[id] == nil {
		d[id] = map[string]map[string]map[string]string{}
	}
	if d[id][prefix] == nil {
		d[id][prefix] = map[string]map[string]string{}
	}
	d[id][prefix][day] = counters
}

// Acks is drain id → key prefix → the days the control plane recorded.
type Acks map[string]map[string][]string

// NewDrainID is sortable by when the drain started, and unique across boxes on one store. It
// carries no ':', which is what lets the first ':' of "<id>:<bucket>" split it.
func NewDrainID(now time.Time) string {
	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix)
	return now.UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(suffix)
}

// UsageBucket names the live counter a request lands in: its key's prefix and the UTC day it was
// served, off the same clock as the key's spend, so the control plane's day and month are the
// store's own.
func UsageBucket(prefix string, now time.Time) string { return Bucket(prefix, domain.DayOf(now)) }

// Bucket joins a prefix and a day as the store names a counter. A blank day is the bare prefix: a
// counter from before buckets carried one.
func Bucket(prefix, day string) string {
	if day == "" {
		return prefix
	}
	return prefix + ":" + day
}

// SplitBucket is Bucket undone: the prefix and the day, "" when the bucket carries none.
func SplitBucket(bucket string) (prefix, day string) {
	if i := len(bucket) - len(":2006-01-02"); i > 0 && bucket[i] == ':' {
		if _, err := time.Parse("2006-01-02", bucket[i+1:]); err == nil {
			return bucket[:i], bucket[i+1:]
		}
	}
	return bucket, ""
}

// State is the desired-state push: apply what the payload names, delete what it does not, and
// store the hashes it carried — all in one transaction, so the hashes never claim state that
// did not land. Hashes is what the control plane diffs against before deciding to push at all.
type State interface {
	Hashes(ctx context.Context) (map[string]string, error)
	Apply(ctx context.Context, push StatePush) (StateCounts, error)
}

// Store is every repository at once, for wiring. Services take only the interfaces they use.
type Store struct {
	Keys     Keys
	Groups   Groups
	Routes   Routes
	Sessions Sessions
	InFlight InFlight
	Health   Health
	Usage    Usage
	Limits   Limits
	State    State
	// ProviderKeys is unused on an ingress, which dials no vendor.
	ProviderKeys ProviderKeys
	// Ping reports whether the store answers: the health check asks it, and the spool replays only
	// while it does.
	Ping func(ctx context.Context) error
}

// The upsert shapes the control plane pushes. Deliberately flat strings, matching the wire: the
// comma lists are parsed on read, where a stale record from an older control plane is still
// readable.

type KeyUpsert struct {
	MeterID     string // sha256(secret) hex — the record id
	Prefix      string
	Team        string
	Status      string
	Groups      string // comma list of Model Group names
	Allow       string // comma list
	Deny        string // comma list
	Limited     bool
	LogPayloads bool
	Geography   string
	Budget      int64 // the key's cap, nano-USD
	// BudgetWindow is what Spent counts against the cap: domain.WindowMonth (blank) or WindowTotal.
	BudgetWindow string
	Limits       string // the team's as an older control plane pushed them here; blank = the team record's
	KeyLimits    string // rows of the key's own as an older control plane pushed them; blank = the team record's
	CapMessage   string // the 402 text as an older control plane pushed it here; the team record's otherwise
	// Former is the ids this key had before its secret was rotated, comma list. A state push moves
	// the record a store still holds under one of them to MeterID, so its spend stays with the key.
	Former string
}

// FormerHeld is the id a store holds this key under from before a rotation: "" when it holds
// MeterID already, or none of Former.
func (k KeyUpsert) FormerHeld(holds func(id string) bool) string {
	if holds(k.MeterID) {
		return ""
	}
	for _, id := range strings.Split(k.Former, ",") {
		if id = strings.TrimSpace(id); id != "" && holds(id) {
			return id
		}
	}
	return ""
}

type GroupUpsert struct {
	Name   string
	Models string // comma list
}

type TeamUpsert struct {
	Team        string // Grove Team doc name — the record id
	Limited     bool
	LogPayloads bool
	Limits      string // comma list of metric:window:value[:model] — the team's, counted under the team
	KeyLimits   string // same shape, counted under each of the team's keys that has none of its own
	CapMessage  string // the 402 text once one of its keys' caps is spent; blank = the default
	AllowedIPs  string // comma list of CIDR ranges its keys may be used from; blank = anywhere
}

// ErrUnnamedAccrual refuses an accrual with no ID: without one it would share its landed-once
// marker with every other such request, and all but the first would be dropped.
var ErrUnnamedAccrual = errors.New("accrual carries no request id")

// Accrual is one metered request. Fields already carry the cost beside the counters; Cost is
// repeated so the store can move the key's spend for the month without reading the map back.
type Accrual struct {
	// ID is the request id: what makes the request land once, however often it is sent.
	ID     string           `json:"id"`
	Prefix string           `json:"prefix"`
	Fields map[string]int64 `json:"fields"`
	Cost   int64            `json:"cost"`
	// Key is the record (sha256 hex) whose spend moves; blank moves nobody's. Budget is the cap
	// the key's balance is reported against, so the drain carries this store's own view of it.
	Key    string `json:"key"`
	Budget int64  `json:"budget"`
}

// The state-push shapes (plan_agent_state_sync.md). A nil section is untouched; a present one is
// authoritative for its namespace, so anything it does not name is deleted. teams and keys arrive
// in buckets (domain.BucketOf) and each bucket prunes only its own members.

type StatePush struct {
	Groups *GroupsPush
	Teams  map[string]TeamBucket // bucket label → contents; empty Records = prune the bucket
	Keys   map[string]KeyBucket
	Routes *RoutesPush
}

type TeamBucket struct {
	Hash    string
	Records []TeamUpsert
}

type GroupsPush struct {
	Hash    string
	Records []GroupUpsert
}

type KeyBucket struct {
	Hash    string
	Records []KeyUpsert
}

type RoutesPush struct {
	Hash  string
	Table map[string][]domain.Route
}

// StateCounts is records written per section, informational for the control plane's run log.
type StateCounts struct {
	Groups int `json:"groups"`
	Teams  int `json:"teams"`
	Keys   int `json:"keys"`
	Routes int `json:"routes"`
}
