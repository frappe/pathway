package redis

import (
	"context"

	"github.com/bytedance/sonic"
	"github.com/redis/go-redis/v9"

	"github.com/frappe/pathway/internal/domain"
	"github.com/frappe/pathway/internal/repository"
)

// grove:state_hash — one hash of section/bucket fields ("groups", "routes", "keys:a0"), written in the same transaction as the records they describe. Losing the store
// loses these too, which is what makes the next control-plane tick re-push everything.
const stateHashKey = "grove:state_hash"

type state struct{ rdb *redis.Client }

func (s state) Hashes(ctx context.Context) (map[string]string, error) {
	return s.rdb.HGetAll(ctx, stateHashKey).Result()
}

// Apply projects the push in one MULTI: upserts, prunes-by-absence, and the hash writes land
// together or not at all. The reads (what each namespace currently holds) happen before the
// transaction — pushes are serialized control-plane side, so nothing races them.
func (s state) Apply(ctx context.Context, push repository.StatePush) (repository.StateCounts, error) {
	var counts repository.StateCounts

	held := map[string][]string{}
	for prefix, present := range map[string]bool{
		"model_group:": push.Groups != nil,
		"team:":        push.Teams != nil,
		"key:":         push.Keys != nil,
		"deploy:":      push.Routes != nil,
	} {
		if !present {
			continue
		}
		ids, err := scanKeys(ctx, s.rdb, prefix)
		if err != nil {
			return counts, err
		}
		held[prefix] = ids
	}

	_, err := s.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		if push.Groups != nil {
			counts.Groups = applyGroups(ctx, p, *push.Groups, held["model_group:"])
		}
		if push.Teams != nil {
			counts.Teams = applyTeams(ctx, p, push.Teams, held["team:"])
		}
		if push.Keys != nil {
			counts.Keys = applyKeys(ctx, p, push.Keys, held["key:"])
		}
		if push.Routes != nil {
			if err := applyRoutes(ctx, p, *push.Routes, held["deploy:"], &counts.Routes); err != nil {
				return err
			}
		}
		return nil
	})
	return counts, err
}

func applyGroups(ctx context.Context, p redis.Pipeliner, push repository.GroupsPush, held []string) int {
	named := map[string]bool{}
	for _, rec := range push.Records {
		if rec.Name == "" {
			continue
		}
		named[rec.Name] = true
		p.HSet(ctx, "model_group:"+rec.Name, map[string]any{"models": rec.Models})
	}
	deleteUnnamed(ctx, p, "model_group:", held, func(id string) bool { return named[id] })
	p.HSet(ctx, stateHashKey, "groups", push.Hash)
	return len(named)
}

// applyTeams lands the team buckets as applyKeys lands the key buckets: a bucket prunes only its
// own members, and one pushed empty drops its hash.
func applyTeams(ctx context.Context, p redis.Pipeliner, buckets map[string]repository.TeamBucket, held []string) int {
	named, count := map[string]bool{}, 0
	for label, bucket := range buckets {
		for _, rec := range bucket.Records {
			if rec.Team == "" {
				continue
			}
			named[rec.Team] = true
			count++
			writeTeam(ctx, p, rec)
		}
		setBucketHash(ctx, p, "teams:"+label, bucket.Hash, len(bucket.Records))
	}
	deleteUnnamed(ctx, p, "team:", held, func(id string) bool {
		_, pushed := buckets[domain.BucketOf(id)]
		return !pushed || named[id]
	})
	return count
}

// applyKeys moves a rotated key's record to its new id before writing it, so its spend counters go
// with it; the prune below then finds nothing under the old id.
func applyKeys(ctx context.Context, p redis.Pipeliner, buckets map[string]repository.KeyBucket, held []string) int {
	named, count := map[string]bool{}, 0
	holds := map[string]bool{}
	for _, id := range held {
		holds[id] = true
	}
	for label, bucket := range buckets {
		for _, rec := range bucket.Records {
			if rec.MeterID == "" {
				continue
			}
			named[rec.MeterID] = true
			count++
			if former := rec.FormerHeld(func(id string) bool { return holds[id] }); former != "" {
				p.Rename(ctx, "key:"+former, "key:"+rec.MeterID)
				delete(holds, former)
				holds[rec.MeterID] = true
			}
			writeKey(ctx, p, rec)
		}
		setBucketHash(ctx, p, "keys:"+label, bucket.Hash, len(bucket.Records))
	}
	deleteUnnamed(ctx, p, "key:", held, func(id string) bool {
		_, pushed := buckets[domain.BucketOf(id)]
		return !pushed || named[id]
	})
	return count
}

func applyRoutes(ctx context.Context, p redis.Pipeliner, push repository.RoutesPush, held []string, count *int) error {
	named := map[string]bool{}
	for model, table := range push.Table {
		if len(table) == 0 {
			continue // equivalent to absent — the prune below retires it
		}
		encoded, err := sonic.Marshal(table)
		if err != nil {
			return err
		}
		named[model] = true
		*count++
		p.Set(ctx, "deploy:"+model, encoded, 0)
	}
	deleteUnnamed(ctx, p, "deploy:", held, func(id string) bool { return named[id] })
	p.HSet(ctx, stateHashKey, "routes", push.Hash)
	return nil
}

// setBucketHash stores a pushed bucket's hash, or drops the field for a bucket pushed empty —
// its last record was deleted, so the control plane's snapshot no longer has a hash for it.
func setBucketHash(ctx context.Context, p redis.Pipeliner, field, hash string, records int) {
	if records == 0 {
		p.HDel(ctx, stateHashKey, field)
		return
	}
	p.HSet(ctx, stateHashKey, field, hash)
}

// deleteUnnamed prunes every held id the push did not keep. This is the only way a record
// leaves this box — there is no tombstone path.
func deleteUnnamed(ctx context.Context, p redis.Pipeliner, prefix string, held []string, keep func(string) bool) {
	for _, id := range held {
		if !keep(id) {
			p.Del(ctx, prefix+id)
		}
	}
}
