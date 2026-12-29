package patches

import (
	"context"
	"fmt"
	"slices"

	"github.com/redis/go-redis/v9"
)

// carryScript raises each key's spend record to what the key's own record counts, field by field,
// and never lowers one.
//
// KEYS key:<meter id>, ...
var carryScript = redis.NewScript(`
for _, key in ipairs(KEYS) do
  local prefix = redis.call('HGET', key, 'prefix')
  local record = prefix and prefix ~= '' and 'spend:' .. prefix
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

// carrySpend brings what a build from before spend:<key prefix> counted on each key's own record
// under its prefix, so a key keeps what it spent when its record goes. SCAN can name a key twice.
// ponytail: delete once the store drops the key record's own spent fields (its spendLua).
func carrySpend(ctx context.Context, rdb *redis.Client) (string, error) {
	var records []string
	scan := rdb.Scan(ctx, 0, "key:*", 1000).Iterator()
	for scan.Next(ctx) {
		records = append(records, scan.Val())
	}
	if err := scan.Err(); err != nil {
		return "", err
	}
	for chunk := range slices.Chunk(records, 1000) {
		if err := carryScript.Run(ctx, rdb, chunk).Err(); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("spend carried under the key prefix for %d keys", len(records)), nil
}
