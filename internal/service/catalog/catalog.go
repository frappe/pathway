// Package catalog answers what models a key may see.
package catalog

import (
	"context"
	"maps"
	"slices"

	"github.com/frappe/pathway/internal/domain"
	"github.com/frappe/pathway/internal/repository"
	"github.com/frappe/pathway/internal/service/admission"
)

type Service struct {
	routes repository.Routes
}

func New(routes repository.Routes) *Service {
	return &Service{routes: routes}
}

// ForIdentity is the models this key may use on a surface: those its groups and its own allow/deny
// resolve to (domain.CanUse, the inference path's own decision) that have a priced placement
// natively answering the dialect. Access fails closed, so only a name the key holds can pass, and
// the store is asked for those tables alone, in one read.
func (s *Service) ForIdentity(ctx context.Context, id admission.Identity, dialect string) ([]Listed, error) {
	held := map[string]bool{}
	for _, names := range []map[string]bool{id.Grant.Models, id.Key.Allow} {
		for model := range names {
			if domain.CanUse(id.Key, id.Grant, model) {
				held[model] = true
			}
		}
	}
	tables, err := s.routes.Tables(ctx, slices.Sorted(maps.Keys(held)))
	if err != nil {
		return nil, domain.Deny(503, "route store error")
	}
	out := make([]Listed, 0, len(tables))
	for _, model := range slices.Sorted(maps.Keys(tables)) {
		rows := tables[model]
		if i := slices.IndexFunc(rows, func(route domain.Route) bool {
			return route.IsPriced() && route.SpeaksDialect(dialect)
		}); i >= 0 {
			out = append(out, Listed{ID: model, DisplayName: rows[i].DisplayName, SupportedReasoningEfforts: rows[i].SupportedReasoningEfforts})
		}
	}
	return out, nil
}

// Listed is one model a key may see. Every row of a model carries the same stamp, so the display
// name and the efforts are read off the row that let it in.
type Listed struct {
	ID                        string
	DisplayName               string // blank when the control plane pushed none
	SupportedReasoningEfforts []string
}
