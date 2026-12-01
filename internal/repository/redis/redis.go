// Package redis is the only place in the binary that knows Redis exists. Every key name, every
// hash field and every TTL lives here; the services above it see domain types and plain values.
package redis

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/frappe/pathway/internal/repository"
)

// Client owns the connection. The repositories are thin values over it — separate types because
// three of them answer to Get and one struct cannot.
type Client struct {
	rdb       *redis.Client
	retention func() time.Duration
}

// New dials one Redis: loopback, or the Network's shared store, which needs a password. retention
// is usage_retention, read per write: how long a landed request is remembered.
func New(addr, password string, retention func() time.Duration) *Client {
	return &Client{rdb: redis.NewClient(&redis.Options{Addr: addr, Password: password}), retention: retention}
}

// onceScript is body behind a marker, set if absent: KEYS[1] names it and ARGV[1] is the seconds
// it is kept. A run that finds it already there writes nothing and answers -1. body reads its own
// keys from KEYS[2] on, its own arguments from ARGV[2] on, and answers 1. Every write that adds
// goes through it, because an add is not safe to run twice and the client sends a command again
// when it lost the reply (a read timeout, a closed connection): the first copy may have run.
func onceScript(body string) *redis.Script {
	return redis.NewScript(`
if not redis.call('SET', KEYS[1], '1', 'NX', 'EX', ARGV[1]) then
  return -1
end
` + body)
}

// landOnce runs a onceScript behind marker, kept keep. → whether it wrote now.
func landOnce(ctx context.Context, rdb *redis.Client, script *redis.Script, marker string, keep time.Duration, keys []string, args ...any) (bool, error) {
	args = append([]any{int(keep.Seconds())}, args...)
	landed, err := script.Run(ctx, rdb, append([]string{marker}, keys...), args...).Int()
	return landed == 1, err
}

// Ping fails fast at startup: a gateway that cannot reach its store serves nothing, and finding
// out on the first customer request would report it as a routing fault.
func (c *Client) Ping(ctx context.Context) error { return c.rdb.Ping(ctx).Err() }

func (c *Client) Close() error { return c.rdb.Close() }

// Store hands out every repository over this one connection.
func (c *Client) Store() repository.Store {
	return repository.Store{
		Keys:     keys{c.rdb},
		Groups:   groups{c.rdb},
		Routes:   routes{c.rdb},
		Sessions: sessions{c.rdb},
		InFlight: inFlight{c.rdb},
		Health:   health{c.rdb},
		Usage:    usage{c.rdb, c.retention},
		Limits:   limits{c.rdb},
		State:    state{c.rdb},

		ProviderKeys: providerKeys{c.rdb},
	}
}
