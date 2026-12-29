// Package patches holds the one-off changes a release makes to what the store already holds: a
// file a patch, and a line in all for each.
package patches

import (
	"context"

	"github.com/redis/go-redis/v9"
)

// all is every patch this binary ships, in the order they run. Each is safe to run again, owns its
// Lua whole, and answers a line saying what it did.
var all = []func(ctx context.Context, rdb *redis.Client) (string, error){
	carrySpend,
}

// Run runs every patch and stops at the first that fails. → a line for each that ran.
func Run(ctx context.Context, rdb *redis.Client) ([]string, error) {
	done := make([]string, 0, len(all))
	for _, patch := range all {
		line, err := patch(ctx, rdb)
		if err != nil {
			return done, err
		}
		done = append(done, line)
	}
	return done, nil
}
