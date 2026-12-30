package middleware

import (
	"net/http"
	"strings"

	"github.com/bytedance/sonic"

	"github.com/frappe/pathway/internal/domain"
	"github.com/frappe/pathway/internal/service/guardrail"
)

func init() {
	Register("guardrail", newGuardrail)
}

// guardrail runs the guardrails the caller's team switched on (service/guardrail) before the
// request is routed, so the upstream, ours or a vendor's, is sent what they left on every attempt.
// A body one of them cannot check is refused. An upload and an upgrade carry no JSON body and
// pass as they are.
func newGuardrail(Deps) (Middleware, error) {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			state := From(r)
			if state.Body == nil {
				next.ServeHTTP(w, r)
				return
			}
			redacted, err := guardrail.Apply(state.Identity.Key, state.Body)
			if err != nil {
				Deny(w, r, err)
				return
			}
			if len(redacted) > 0 {
				encoded, err := sonic.Marshal(state.Body)
				if err != nil {
					Deny(w, r, domain.Deny(http.StatusInternalServerError, "gateway error"))
					return
				}
				restoreBody(r, encoded)
				state.Redacted, state.Forward = redacted, encoded
				w.Header().Set("X-Grove-Redacted", strings.Join(redacted, ", "))
			}
			next.ServeHTTP(w, r)
		})
	}, nil
}
