package domain

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"
)

// KeyRecord is key:<sha256(secret)>: the credential and the whole policy behind it. The team is
// the ledger the control plane bills; the KEY is what every gate reads — its models, its
// geography, its rate limits and the cap it was handed out of the team's balance. One key lives
// in one geography, so the store it lands on gates that cap exactly however many keys the team
// holds elsewhere. A key the control plane has not pushed reads back as the zero value, which
// grants nothing.
type KeyRecord struct {
	Status    string          // "active" | "revoked"
	Team      string          // Grove Team doc name — the tenant boundary the cache salt and payload log key on
	KeyPrefix string          // display id, for logs and usage attribution
	Groups    map[string]bool // Model Group names; empty = ungrouped (grants nothing by itself)
	Allow     map[string]bool // models this key may call on top of its groups'
	Deny      map[string]bool // models this key may not call, whatever granted them
	// Limited is the control plane's verdict that the TEAM's balance is spent → 402 on every
	// key it holds, whatever this store's own counter says.
	Limited bool
	// LogPayloads opts this key's prompts and outputs into the payload log — the one piece of
	// customer CONTENT the platform may retain, so it is off unless the control plane says
	// otherwise, and a record from before the field existed reads as off.
	LogPayloads bool
	// Geography pins this key to one geography's gateways; blank serves anywhere.
	Geography string
	// Budget is the cap the control plane set (nano-USD), what this key is gated on; Spent is what
	// this store has counted against it, moved by every metered request and never by a push. What
	// Spent counts is BudgetWindow's: WindowMonth (or blank) is the current UTC month — a new month
	// starts at 0 with nothing reset, the store keeps one counter per month and reads the current
	// one; WindowTotal is everything since the key was pushed, so a spent key stays spent. This
	// box's balance for the key is Budget − Spent.
	Budget       int64
	Spent        int64
	BudgetWindow string
	// Limits is the team's rate limits — its tier's rows — counted per model under the team, so
	// every key of the team draws on one window. Off the team's record (Under); off this key's own
	// only when a control plane from before team records pushed them here. KeyLimits are the key's
	// per-key rows, counted per model under the key: a second gate beneath the team's, the lower
	// refusing first. Off the team's record (Under); off this key's own only when an older control
	// plane pushed rows of its own here. Either empty = no gate of that kind (Holders).
	Limits    []Limit
	KeyLimits []Limit
	// CapMessage is what the 402 says once this key's cap is spent: the control plane's text for
	// the team, a trial's "upgrade to go on", off the team's record (Under); blank is the default.
	// A limited team's keys keep the default whatever it says — that hold is not the cap's.
	CapMessage string
	// AllowedIPs is where the key may be used from, off the team's record (Under); none = anywhere.
	AllowedIPs []netip.Prefix
	// Secrets is what the team asked done with a secret in a prompt, off its record (Under):
	// SecretsRedact, or blank to forward the prompt as sent.
	Secrets string
}

// GroupRecord is what a Model Group grants everyone in it, stored under model_group:<name>. A group
// the control plane has not pushed reads back as the zero value, which grants nothing.
type GroupRecord struct {
	Models map[string]bool // models the group grants
}

// TeamRecord is team:<Grove Team id>: what is the team's and holds for every key it owns, so a
// team suspended is one record, not one field on each of its keys. Verdicts, settings and the
// limits its keys share — nothing here counts; the cap, its window and its spend stay on the key.
type TeamRecord struct {
	Limited     bool           // the team's balance is spent → 402 on every key it holds
	LogPayloads bool           // its keys' prompts and outputs go to the payload log
	Limits      []Limit        // the team's rate limits, its tier's rows; none = uncapped
	KeyLimits   []Limit        // its per-key rows: counted under each of its keys on its own
	CapMessage  string         // what the 402 says once one of its keys' caps is spent; blank = the default
	AllowedIPs  []netip.Prefix // where its keys may be used from; none = anywhere
	Secrets     string         // what is done with a secret in a prompt: SecretsRedact, or blank = forwarded
}

// Under is the key's policy with its team's applied: the team's verdicts, flags, cap message,
// allowed addresses and limits stand in for the copies a key record carried before teams were
// pushed. Limits still on the key record are kept: only a control plane from before team records
// writes them there. The team's per-key rows are the key's own where it has none.
func (k KeyRecord) Under(team TeamRecord) KeyRecord {
	k.Limited, k.LogPayloads, k.CapMessage = team.Limited, team.LogPayloads, team.CapMessage
	k.AllowedIPs, k.Secrets = team.AllowedIPs, team.Secrets
	if len(k.Limits) == 0 {
		k.Limits = team.Limits
	}
	if len(k.KeyLimits) == 0 {
		k.KeyLimits = team.KeyLimits
	}
	return k
}

// SecretsRedact is a team's policy that a secret in a prompt is replaced before the request goes on.
const SecretsRedact = "redact"

// ParseSecrets reads the policy a push carries. One this binary does not know is an error, never
// read as blank: that would forward the prompts of a team that asked for something stricter.
func ParseSecrets(policy string) (string, error) {
	if policy != "" && policy != SecretsRedact {
		return "", fmt.Errorf("secrets %q: want %q or blank", policy, SecretsRedact)
	}
	return policy, nil
}

// RedactsSecrets reports whether the key's prompts have their secrets replaced. Any policy does
// it: one a newer binary stored and this one cannot name still asked for no less.
func (k KeyRecord) RedactsSecrets() bool { return k.Secrets != "" }

// Exhausted reports whether the key has run out: the control plane's verdict on its team, or this
// box's own view of the key's cap for the month.
func (k KeyRecord) Exhausted() bool { return k.Limited || k.Spent >= k.Budget }

// MonthOf names the month a spend counts in, "2006-01" in UTC: the field the store keeps a key's
// Spent under, and what the control plane's monthly cap is for.
func MonthOf(t time.Time) string { return t.UTC().Format("2006-01") }

// The budget windows a key's cap may be gated over. Blank reads as the month.
const (
	WindowMonth = "month"
	WindowTotal = "total"
)

// IsBudgetWindow reports whether w names a window this binary can gate.
func IsBudgetWindow(w string) bool { return w == "" || w == WindowMonth || w == WindowTotal }

// DayOf names the day a request's usage counts in, "2006-01-02" in UTC: the bucket the store keeps
// a key's live counters under, and the day the control plane records them on.
func DayOf(t time.Time) string { return t.UTC().Format("2006-01-02") }

// ExhaustedDenial is the 402 for an exhausted key, nil otherwise. The cap spent answers the key's
// CapMessage when the control plane pushed one; the control plane's verdict on the team keeps the
// default text, which is also the cap's when no message was pushed — then a client cannot tell,
// and need not, which side noticed first.
func ExhaustedDenial(key KeyRecord) error {
	if !key.Exhausted() {
		return nil
	}
	if key.CapMessage != "" && !key.Limited {
		return Deny(402, key.CapMessage)
	}
	return Deny(402, "key credits exhausted")
}

// CanUse is the access decision: the grant of every group the key is in, plus its own Allow,
// minus its Deny. The union is already merged into grp by the time it gets here. Deny wins over
// every grant. Fails closed — no group and no Allow reaches nothing.
func CanUse(key KeyRecord, grp GroupRecord, model string) bool {
	if key.Deny[model] {
		return false
	}
	return grp.Models[model] || key.Allow[model]
}

// Evaluate is the pure admission decision: an HTTP status (200 admits) and a reason. The
// credential is checked first, so a revoked key is 401 even when it is also over quota.
func Evaluate(key KeyRecord, grp GroupRecord, model string) (int, string) {
	if key.Status != "active" {
		return 401, "key revoked or inactive"
	}
	if err := ExhaustedDenial(key); err != nil {
		var denial Denial
		errors.As(err, &denial)
		return denial.Status, denial.Reason
	}
	if !CanUse(key, grp, model) {
		return 403, "access not allowed for model " + model
	}
	return 200, ""
}

// GeographyDenial refuses a key pinned to a geography other than this gateway's. A gateway with
// no geography refuses every pinned key: fail closed.
func GeographyDenial(key KeyRecord, geography string) error {
	if key.Geography == "" || key.Geography == geography {
		return nil
	}
	return Deny(403, "this key is restricted to geography "+key.Geography)
}

// AddressDenial refuses a key used from an address outside its team's allowed ones.
func AddressDenial(key KeyRecord, address string) error {
	if AddressAllowed(key.AllowedIPs, address) {
		return nil
	}
	return Deny(403, "this key is not allowed from "+address)
}

// AddressAllowed reports whether address is in one of the allowed ranges; none is anywhere. An
// address that does not read is in none of them: fail closed.
func AddressAllowed(allowed []netip.Prefix, address string) bool {
	if len(allowed) == 0 {
		return true
	}
	// An address this build cannot read is the zero Addr, which no prefix contains.
	from, _ := netip.ParseAddr(address)
	from = from.Unmap()
	for _, prefix := range allowed {
		if prefix.Contains(from) {
			return true
		}
	}
	return false
}

// ParseAllowedIPs reads the comma list of CIDR ranges a push carries. An entry it cannot read is an
// error, never a range quietly dropped: the last one dropped would open the key to everywhere.
func ParseAllowedIPs(list string) ([]netip.Prefix, error) {
	var allowed []netip.Prefix
	for _, entry := range strings.Split(list, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		prefix, err := netip.ParsePrefix(entry)
		if err != nil {
			return nil, fmt.Errorf("allowed ip %q: want a CIDR range", entry)
		}
		allowed = append(allowed, prefix)
	}
	return allowed, nil
}

// ModelSet parses one of the comma-joined lists the control plane writes — models, or the group
// names on a key record. Blank → nil, which is a map that answers false to everything, the
// fail-closed default.
func ModelSet(csv string) map[string]bool {
	csv = strings.TrimSpace(csv)
	if csv == "" {
		return nil
	}
	out := map[string]bool{}
	for _, m := range strings.Split(csv, ",") {
		if m = strings.TrimSpace(m); m != "" {
			out[m] = true
		}
	}
	return out
}
