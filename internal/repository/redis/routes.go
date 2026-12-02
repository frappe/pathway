package redis

import (
	"context"
	"errors"
	"slices"

	"github.com/bytedance/sonic"
	"github.com/redis/go-redis/v9"

	"github.com/frappe/pathway/internal/domain"
)

// deploy:<model> — a JSON array of placements, replaced whole on each push and never expiring.
// The absence of the key is what a fully drained model looks like, and what makes it 503.
type routes struct{ rdb *redis.Client }

func (r routes) Get(ctx context.Context, model string) ([]domain.Route, error) {
	raw, err := r.rdb.Get(ctx, "deploy:"+model).Result()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return decodeTable(raw)
}

func decodeTable(raw string) ([]domain.Route, error) {
	var table []domain.Route
	if err := sonic.Unmarshal([]byte(raw), &table); err != nil {
		return nil, err
	}
	return table, nil
}

func deployKeys(models []string) []string {
	redisKeys := make([]string, len(models))
	for i, model := range models {
		redisKeys[i] = "deploy:" + model
	}
	return redisKeys
}

// Models is every model with a placement, sorted: a walk of the whole keyspace, so only a push
// that prunes asks for it.
func (r routes) Models(ctx context.Context) ([]string, error) {
	found, err := scanKeys(ctx, r.rdb, "deploy:", "*")
	if err != nil {
		return nil, err
	}
	slices.Sort(found)
	return slices.Compact(found), nil
}

func (r routes) Tables(ctx context.Context, models []string) (map[string][]domain.Route, error) {
	if len(models) == 0 {
		return nil, nil
	}
	values, err := r.rdb.MGet(ctx, deployKeys(models)...).Result()
	if err != nil {
		return nil, err
	}
	tables := map[string][]domain.Route{}
	for i, value := range values {
		raw, held := value.(string)
		if !held {
			continue
		}
		table, err := decodeTable(raw)
		if err != nil {
			return nil, err
		}
		if len(table) > 0 {
			tables[models[i]] = table
		}
	}
	return tables, nil
}

func (r routes) Replace(ctx context.Context, model string, table []domain.Route) error {
	encoded, err := sonic.Marshal(table)
	if err != nil {
		return err
	}
	return r.rdb.Set(ctx, "deploy:"+model, encoded, 0).Err()
}

func (r routes) DeleteModels(ctx context.Context, models []string) error {
	if len(models) == 0 {
		return nil
	}
	return r.rdb.Del(ctx, deployKeys(models)...).Err()
}
