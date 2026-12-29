// Package patches holds the one-off changes a release makes to what the store already holds: a
// file a patch, and a line in all for each.
package patches

import (
	"context"
	"fmt"
	"slices"

	"github.com/redis/go-redis/v9"
)

// all is every patch this binary ships, in the order they are meant to run. Each is safe to run
// again, owns its Lua whole, and answers a line saying what it did.
var all = []patch{
	{"carry_spend", carrySpend},
}

type patch struct {
	name string
	run  func(ctx context.Context, rdb *redis.Client) (string, error)
}

// Names is what the control plane is told this binary ships. It decides which of them a store
// still needs, and asks for each by name.
func Names() []string {
	names := make([]string, len(all))
	for i, patch := range all {
		names[i] = patch.name
	}
	return names
}

// Run runs the patch of that name. Nothing is undone when it fails: Redis rolls nothing back, and
// a patch half run is one to run again. → the line saying what it did.
func Run(ctx context.Context, rdb *redis.Client, name string) (string, error) {
	index := slices.IndexFunc(all, func(patch patch) bool { return patch.name == name })
	if index < 0 {
		return "", fmt.Errorf("no patch named %q", name)
	}
	return all[index].run(ctx, rdb)
}
