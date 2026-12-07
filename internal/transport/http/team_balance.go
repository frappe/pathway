package http

import (
	"net/http"
	"time"

	"github.com/frappe/pathway/internal/domain"
	"github.com/frappe/pathway/internal/transport/respond"
)

// window is one span of a team's pool, in US dollars to the cent. Remaining is what may still be
// spent before ResetsAt, floored at zero.
type window struct {
	Limit     usd    `json:"limit"`
	Spent     usd    `json:"spent"`
	Remaining usd    `json:"remaining"`
	ResetsAt  string `json:"resets_at"`
}

type teamBalanceBody struct {
	Week  window `json:"week"`
	Month window `json:"month"`
}

// handleTeamBalance answers GET /v1/team/balance: the pool a pooled key draws on. The month's
// remaining is this slice's plus the full cap of each slice to come, since an idle slice's is gone.
func (s *Server) handleTeamBalance(w http.ResponseWriter, r *http.Request) {
	identity, ok := s.identifyCaller(w, r)
	if !ok {
		return
	}
	key := identity.Key
	if !key.Pooled {
		respond.ErrorFor(w, r, http.StatusNotFound, "this key has its own cap, read GET /v1/key/balance")
		return
	}
	now := s.admission.Now().UTC()
	left := max(key.SliceBudget-key.SliceSpent, 0)
	monthEnds := time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	respond.JSON(w, teamBalanceBody{
		Week: window{
			Limit: usd(key.SliceBudget), Spent: usd(key.SliceSpent), Remaining: usd(left),
			ResetsAt: key.SliceEnds.Format(time.RFC3339),
		},
		Month: window{
			Limit: usd(key.Budget), Spent: usd(key.Spent),
			Remaining: usd(left + key.SliceBudget*int64(4-domain.SliceOf(now))),
			ResetsAt:  monthEnds.Format(time.RFC3339),
		},
	})
}
