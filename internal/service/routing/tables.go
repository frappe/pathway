package routing

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/frappe/pathway/internal/domain"
	"github.com/frappe/pathway/internal/repository"
)

// tables keeps each model's route table for a moment after it is read: a pick reads it on every
// request and every fallback, and it changes only on a push.
type tables struct {
	routes repository.Routes
	// ttl is how long a table read is kept. Nil or 0 reads the store on every pick.
	ttl  func() time.Duration
	held sync.Map // model → heldTable
}

type heldTable struct {
	table []domain.Route
	until time.Time
}

// get is the model's table, the caller's own copy: a pick filters it and fills it in place. Only
// a table with a placement is kept, so a name no model has holds nothing here, and a store that
// cannot be read is an error whatever is held.
func (t *tables) get(ctx context.Context, model string) ([]domain.Route, error) {
	var ttl time.Duration
	if t.ttl != nil {
		ttl = t.ttl()
	}
	if held, ok := t.held.Load(model); ok && ttl > 0 && time.Now().Before(held.(heldTable).until) {
		return slices.Clone(held.(heldTable).table), nil
	}
	table, err := t.routes.Get(ctx, model)
	if err != nil {
		return nil, err
	}
	if ttl <= 0 || len(table) == 0 {
		t.held.Delete(model)
		return table, nil
	}
	t.held.Store(model, heldTable{table: table, until: time.Now().Add(ttl)})
	return slices.Clone(table), nil
}
