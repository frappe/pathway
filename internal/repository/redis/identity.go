package redis

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/frappe/pathway/internal/domain"
	"github.com/frappe/pathway/internal/repository"
)

// key:<sha256(secret)>, team:<Grove Team> and model_group:<Model Group name>. The key carries
// its own policy — what it may call, where, how fast, and the cap it spends against — because a
// key lives in one geography and so on one store, which is what lets that store gate the cap
// exactly. The team is its own record so a verdict on the team is one write, not one per key; the
// group is its own record so a grant shared by many keys is one write. What a key spent is in
// spend:<key prefix>, a record no push writes: a key whose secret is rotated comes back under a new
// hash and the same prefix, and counts on.

type keys struct{ rdb *redis.Client }

// spendLua is how every script reads and moves a key's spend: charge moves the field in
// spend:<key prefix> and in the key's own record, and spent answers the larger of the two, as a
// string because a Lua number would round a nano-USD total past 14 digits.
// ponytail: the key record's own spent fields are from before spend:<key prefix>, written and read
// still so that build can come back to whole counters. Drop both once it cannot.
const spendLua = `
local function spend_record(key)
  local prefix = redis.call('HGET', key, 'prefix')
  return prefix and prefix ~= '' and 'spend:' .. prefix
end
local function spent_field(key, month)
  if redis.call('HGET', key, 'budget_window') == 'total' then
    return 'spent:total'
  end
  return month
end
local function spent(key, field)
  local own = redis.call('HGET', key, field) or '0'
  local record = spend_record(key)
  local carried = record and redis.call('HGET', record, field) or '0'
  if tonumber(carried) > tonumber(own) then
    return carried
  end
  return own
end
local function charge(key, field, delta)
  redis.call('HINCRBY', key, field, delta)
  local record = spend_record(key)
  if record then
    redis.call('HINCRBY', record, field, delta)
  end
  return spent(key, field)
end
`

// resolveScript follows a credential to its team, its groups and its spend in one call: which to
// read comes off the key record, so a pipeline could not join them. It only fetches; every decision
// over what comes back is made in Go. Replies {key, team, {name, group, ...}, spent}, each record as
// HGETALL answers it and empty when absent.
//
// It reads team:, model_group: and spend: keys it is not handed, so the store must be a single Redis.
//
// KEYS[1] key:<meter id>; ARGV[1] the month's spent field
var resolveScript = redis.NewScript(spendLua + `
local key = redis.call('HGETALL', KEYS[1])
local names, team = '', ''
for i = 1, #key, 2 do
  if key[i] == 'group' then
    names = key[i + 1]
  elseif key[i] == 'team' then
    team = key[i + 1]
  end
end
local teamrec = {}
if team ~= '' then
  teamrec = redis.call('HGETALL', 'team:' .. team)
end
local groups = {}
for name in string.gmatch(names, '[^,]+') do
  name = string.match(name, '^%s*(.-)%s*$')
  if name ~= '' then
    groups[#groups + 1] = name
    groups[#groups + 1] = redis.call('HGETALL', 'model_group:' .. name)
  end
end
return {key, teamrec, groups, spent(KEYS[1], spent_field(KEYS[1], ARGV[1]))}
`)

func (k keys) Resolve(ctx context.Context, meterID string) (repository.Holder, bool, error) {
	res, err := resolveScript.Run(ctx, k.rdb, []string{"key:" + meterID}, spentFieldFor(domain.WindowMonth, time.Now())).Slice()
	if err != nil {
		return repository.Holder{}, false, err
	}
	if len(res) != 4 {
		return repository.Holder{}, false, fmt.Errorf("resolve answered %d records, want 4", len(res))
	}
	key := hashOf(res[0])
	if len(key) == 0 {
		return repository.Holder{}, false, nil
	}
	rec, err := keyRecord(key)
	if err != nil {
		return repository.Holder{}, false, err
	}
	spent, _ := res[3].(string)
	rec.Spent, _ = strconv.ParseInt(spent, 10, 64)
	holder := repository.Holder{Key: rec, Groups: map[string]domain.GroupRecord{}}
	if team := hashOf(res[1]); len(team) > 0 {
		teamRec, err := teamRecord(team)
		if err != nil {
			return repository.Holder{}, false, err
		}
		holder.Team = &teamRec
	}
	groups, _ := res[2].([]any)
	for i := 0; i+1 < len(groups); i += 2 {
		name, _ := groups[i].(string)
		holder.Groups[name] = domain.GroupRecord{Models: domain.ModelSet(hashOf(groups[i+1])["models"])}
	}
	return holder, true, nil
}

// hashOf reads a script's field, value, ... reply as the map HGETALL would have answered.
func hashOf(reply any) map[string]string {
	flat, _ := reply.([]any)
	h := make(map[string]string, len(flat)/2)
	for i := 0; i+1 < len(flat); i += 2 {
		field, _ := flat[i].(string)
		h[field], _ = flat[i+1].(string)
	}
	return h
}

// spentFieldFor names the hash field a key's spend lands under. For a key capped by the month it
// is the month of now: a month not yet written reads 0, so a new month needs no reset, and earlier
// months' fields stay behind, ~20 bytes a key a month, with nothing reading them. For a key capped
// for life (domain.WindowTotal) it is the one field spent:total, which never turns over.
// ponytail: month fields accumulate one per key per month; HDEL the previous month on first write if it ever matters.
// ponytail: a spend record outlives its key, ~100 bytes a revoked key. Sweep the prefixes no key record names if it ever matters.
func spentFieldFor(window string, now time.Time) string {
	if window == domain.WindowTotal {
		return "spent:total"
	}
	return "spent:" + domain.MonthOf(now)
}

// keyRecord reads a record as HGETALL answered it. Its Spent is not on it: Resolve reads that.
func keyRecord(h map[string]string) (domain.KeyRecord, error) {
	// A push is refused unless every limit reads, so one that does not was written by a newer
	// binary. Serving that key uncapped would hide it.
	limits, err := domain.ParseLimits(h["limits"])
	if err != nil {
		return domain.KeyRecord{}, err
	}
	keyLimits, err := domain.ParseLimits(h["key_limits"])
	if err != nil {
		return domain.KeyRecord{}, err
	}
	window := strings.TrimSpace(h["budget_window"])
	return domain.KeyRecord{
		Status:       h["status"],
		Team:         h["team"],
		KeyPrefix:    h["prefix"],
		Groups:       domain.ModelSet(h["group"]),
		Allow:        domain.ModelSet(h["allow"]),
		Deny:         domain.ModelSet(h["deny"]),
		Limited:      strings.TrimSpace(h["limited"]) == "1",
		LogPayloads:  strings.TrimSpace(h["log_payloads"]) == "1",
		Geography:    strings.TrimSpace(h["geography"]),
		Budget:       int64Field(h, "budget"),
		BudgetWindow: window,
		Limits:       limits,
		KeyLimits:    keyLimits,
		CapMessage:   h["cap_message"],
	}, nil
}

// teamRecord reads a team as HGETALL answered it. A limit or an address range that does not read was
// written by a newer binary, and is refused the way a key's limit is.
func teamRecord(h map[string]string) (domain.TeamRecord, error) {
	limits, err := domain.ParseLimits(h["limits"])
	if err != nil {
		return domain.TeamRecord{}, err
	}
	keyLimits, err := domain.ParseLimits(h["key_limits"])
	if err != nil {
		return domain.TeamRecord{}, err
	}
	allowedIPs, err := domain.ParseAllowedIPs(h["allowed_ips"])
	if err != nil {
		return domain.TeamRecord{}, err
	}
	return domain.TeamRecord{
		Limited:     strings.TrimSpace(h["limited"]) == "1",
		LogPayloads: strings.TrimSpace(h["log_payloads"]) == "1",
		Limits:      limits,
		KeyLimits:   keyLimits,
		CapMessage:  h["cap_message"],
		AllowedIPs:  allowedIPs,
	}, nil
}

// writeTeam lands one team record whole.
func writeTeam(ctx context.Context, p redis.Pipeliner, rec repository.TeamUpsert) {
	p.HSet(ctx, "team:"+rec.Team, map[string]any{
		"limited":      flag(rec.Limited),
		"log_payloads": flag(rec.LogPayloads),
		"limits":       rec.Limits,     // always written: blank is what clears a removed limit
		"key_limits":   rec.KeyLimits,  // always written: blank is what clears the per-key rows
		"cap_message":  rec.CapMessage, // always written: blank is what clears a dropped message
		"allowed_ips":  rec.AllowedIPs, // always written: blank is what opens the team to anywhere again
	})
}

// keyFields is what a push writes. No `spent:<month>` is among them: those are this store's own
// counters, and an HSET here never clears a field it does not name.
func keyFields(rec repository.KeyUpsert) map[string]any {
	return map[string]any{
		"status":        rec.Status,
		"team":          rec.Team,
		"prefix":        rec.Prefix,
		"group":         rec.Groups, // comma list of group names
		"allow":         rec.Allow,
		"deny":          rec.Deny,
		"limited":       flag(rec.Limited),
		"log_payloads":  flag(rec.LogPayloads),
		"geography":     rec.Geography,
		"budget":        strconv.FormatInt(rec.Budget, 10),
		"budget_window": rec.BudgetWindow, // always written: blank (the month) is what clears a dropped total
		"limits":        rec.Limits,       // always written: blank is what clears a removed limit
		"key_limits":    rec.KeyLimits,    // always written: blank is what clears the key's own
		"cap_message":   rec.CapMessage,   // always written: blank is what clears a dropped message
	}
}

// writeKey lands one key record whole.
func writeKey(ctx context.Context, p redis.Pipeliner, rec repository.KeyUpsert) {
	p.HSet(ctx, "key:"+rec.MeterID, keyFields(rec))
}

// Upsert lands each record whole. A push that moves a key to another team writes the record and
// nothing else: the usage splits at the next request counted (accrueScript).
func (k keys) Upsert(ctx context.Context, records []repository.KeyUpsert) error {
	for _, rec := range records {
		if rec.MeterID == "" {
			continue
		}
		_, err := k.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
			writeKey(ctx, p, rec)
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (k keys) Delete(ctx context.Context, ids []string) (int, error) {
	return deletePrefixed(ctx, k.rdb, "key:", ids)
}

// int64Field reads a decimal field, 0 when absent — a record from before the field existed.
func int64Field(h map[string]string, field string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(h[field]), 10, 64)
	return n
}

// adjustScript moves one key's spend once per adjustment id, under the field the key's own window
// names. Replies {spent, code}: code 1 applied, 0 already applied, -1 no such key. The id is kept
// a week: a retry comes within minutes, and the control plane names each adjustment after its own
// row, so ids never recur.
//
// KEYS[1] adjust:<id>, KEYS[2] key:<meter id>; ARGV[1] delta, ARGV[2] seconds to keep the id,
// ARGV[3] the month's spent field (a total key's spend lands under spent:total instead)
var adjustScript = redis.NewScript(spendLua + `
if redis.call('EXISTS', KEYS[2]) == 0 then
  return {'0', -1}
end
local field = spent_field(KEYS[2], ARGV[3])
if redis.call('EXISTS', KEYS[1]) == 1 then
  return {spent(KEYS[2], field), 0}
end
redis.call('SET', KEYS[1], '1', 'EX', ARGV[2])
return {charge(KEYS[2], field, ARGV[1]), 1}
`)

const adjustKeep = 7 * 24 * 60 * 60

func (k keys) AdjustSpent(ctx context.Context, meterID, id string, delta int64) (int64, bool, bool, error) {
	res, err := adjustScript.Run(ctx, k.rdb, []string{"adjust:" + id, "key:" + meterID},
		strconv.FormatInt(delta, 10), adjustKeep, spentFieldFor(domain.WindowMonth, time.Now())).Slice()
	if err != nil || len(res) != 2 {
		return 0, false, false, err
	}
	text, _ := res[0].(string)
	code, _ := res[1].(int64)
	spent, _ := strconv.ParseInt(text, 10, 64)
	return spent, code == 1, code != -1, nil
}

// spentScript answers what each key spent, in the order asked: false for a key the store does not
// hold, 0 for one that never spent.
//
// KEYS key:<meter id>, ...; ARGV[1] the month's spent field
var spentScript = redis.NewScript(spendLua + `
local out = {}
for i, key in ipairs(KEYS) do
  out[i] = redis.call('EXISTS', key) == 1 and spent(key, spent_field(key, ARGV[1]))
end
return out
`)

// Spent reads every id's counter in one round trip, each off the field its window names.
func (k keys) Spent(ctx context.Context, ids []string) (map[string]int64, error) {
	out := map[string]int64{}
	if len(ids) == 0 {
		return out, nil
	}
	records := make([]string, len(ids))
	for i, id := range ids {
		records[i] = "key:" + id
	}
	res, err := spentScript.Run(ctx, k.rdb, records, spentFieldFor(domain.WindowMonth, time.Now())).Slice()
	if err != nil {
		return nil, err
	}
	for i, answer := range res {
		if text, held := answer.(string); held {
			out[ids[i]], _ = strconv.ParseInt(text, 10, 64)
		}
	}
	return out, nil
}

// carryScript raises each key's spend record to what the key's own record counts, field by field,
// and never lowers one.
//
// KEYS key:<meter id>, ...
var carryScript = redis.NewScript(spendLua + `
for _, key in ipairs(KEYS) do
  local record = spend_record(key)
  local own = record and redis.call('HGETALL', key) or {}
  for i = 1, #own, 2 do
    if string.sub(own[i], 1, 6) == 'spent:' then
      local carried = redis.call('HGET', record, own[i]) or '0'
      if tonumber(own[i + 1]) > tonumber(carried) then
        redis.call('HSET', record, own[i], own[i + 1])
      end
    end
  end
end
return #KEYS
`)

// CarrySpend brings what a build from before spend:<key prefix> counted on the key records into
// the spend records, so a key keeps its spend when its record goes. Run before serving, and safe to
// run again: a counter already carried is left alone.
func (c *Client) CarrySpend(ctx context.Context) error {
	ids, err := scanKeys(ctx, c.rdb, "key:")
	if err != nil {
		return err
	}
	for chunk := range slices.Chunk(ids, pipelineChunk) {
		records := make([]string, len(chunk))
		for i, id := range chunk {
			records[i] = "key:" + id
		}
		if err := carryScript.Run(ctx, c.rdb, records).Err(); err != nil {
			return err
		}
	}
	return nil
}

func flag(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

type groups struct{ rdb *redis.Client }

// Get answers the zero value for a group that was never pushed or has been deleted, rather than an
// error, so a key pointing at one falls back to its own Allow list instead of 503ing.
func (g groups) Get(ctx context.Context, name string) (domain.GroupRecord, error) {
	if name == "" {
		return domain.GroupRecord{}, nil
	}
	h, err := g.rdb.HGetAll(ctx, "model_group:"+name).Result()
	if err != nil {
		return domain.GroupRecord{}, err
	}
	return domain.GroupRecord{Models: domain.ModelSet(h["models"])}, nil
}

func (g groups) Upsert(ctx context.Context, records []repository.GroupUpsert) error {
	for _, rec := range records {
		if rec.Name == "" {
			continue
		}
		if err := g.rdb.HSet(ctx, "model_group:"+rec.Name, map[string]any{
			"models": rec.Models,
		}).Err(); err != nil {
			return err
		}
	}
	return nil
}

// deletePrefixed is the only pruning path the admin API has — every other push upserts — so a
// revoked key keeps working on this box until one of these lands. A blank id would name the prefix
// itself, and DEL on "key:" is a different record.
func deletePrefixed(ctx context.Context, rdb *redis.Client, prefix string, ids []string) (int, error) {
	redisKeys := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != "" {
			redisKeys = append(redisKeys, prefix+id)
		}
	}
	if len(redisKeys) == 0 {
		return 0, nil
	}
	return len(redisKeys), rdb.Del(ctx, redisKeys...).Err()
}
