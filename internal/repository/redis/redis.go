// Package redis is the only place in the binary that knows Redis exists. Every key name, every
// hash field and every TTL lives here; the services above it see domain types and plain values.
package redis

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/frappe/pathway/internal/repository"
	"github.com/frappe/pathway/internal/repository/redis/patches"
)

// Client owns the connection. The repositories are thin values over it — separate types because
// three of them answer to Get and one struct cannot.
type Client struct {
	rdb *redis.Client
}

// New dials one Redis: loopback, or the Network's shared store, which needs a password.
func New(addr, password string) *Client {
	return &Client{rdb: redis.NewClient(&redis.Options{Addr: addr, Password: password})}
}

// onceScript is body behind a marker, set if absent and kept ttl: KEYS[1] names it, and a run that
// finds it already there writes nothing and answers -1. body reads its own keys from KEYS[2] on and
// answers 1. Every write that adds goes through it, because an add is not safe to run twice and the
// client sends a command again when it lost the reply (a read timeout, a closed connection): the
// first copy may have run.
func onceScript(ttl time.Duration, body string) *redis.Script {
	return redis.NewScript(fmt.Sprintf(`
if not redis.call('SET', KEYS[1], '1', 'NX', 'EX', %d) then
  return -1
end
`, int(ttl.Seconds())) + body)
}

// landOnce runs a onceScript behind marker. → whether it wrote now.
func landOnce(ctx context.Context, rdb *redis.Client, script *redis.Script, marker string, keys []string, args ...any) (bool, error) {
	landed, err := script.Run(ctx, rdb, append([]string{marker}, keys...), args...).Int()
	return landed == 1, err
}

// Ping reports whether the store answers. Redis refuses it too while it has stopped taking writes,
// is loading, or is stuck in a script.
func (c *Client) Ping(ctx context.Context) error { return c.rdb.Ping(ctx).Err() }

func (c *Client) Close() error { return c.rdb.Close() }

// scanKeys is every key under prefix, the prefix trimmed, a thousand a round trip. SCAN can name a
// key twice.
func scanKeys(ctx context.Context, rdb *redis.Client, prefix string) ([]string, error) {
	var names []string
	var cursor uint64
	for {
		found, next, err := rdb.Scan(ctx, cursor, prefix+"*", 1000).Result()
		if err != nil {
			return nil, err
		}
		for _, key := range found {
			names = append(names, strings.TrimPrefix(key, prefix))
		}
		if cursor = next; cursor == 0 {
			return names, nil
		}
	}
}

// Store hands out every repository over this one connection.
func (c *Client) Store() repository.Store {
	return repository.Store{
		Keys:     keys{c.rdb},
		Groups:   groups{c.rdb},
		Routes:   routes{c.rdb},
		Sessions: sessions{c.rdb},
		InFlight: inFlight{c.rdb},
		Health:   health{c.rdb},
		Usage:    usage{c.rdb},
		Limits:   limits{c.rdb},
		State:    state{c.rdb},

		ProviderKeys: providerKeys{c.rdb},
		Ping:         c.Ping,
		Patches:      patches.Names(),
		Migrate: func(ctx context.Context, patch string) (string, error) {
			return patches.Run(ctx, c.rdb, patch)
		},
	}
}
