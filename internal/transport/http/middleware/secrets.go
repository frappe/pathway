package middleware

import (
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/bytedance/sonic"

	"github.com/frappe/pathway/internal/domain"
	"github.com/frappe/pathway/internal/service/transform"
)

func init() {
	Register("secrets", newSecrets)
}

// secrets replaces the secrets in a prompt before the request is routed, for a team that asked:
// the upstream, ours or a vendor's, is sent [SECRET:<format>] where the key was. A body it cannot
// read is refused rather than forwarded unchecked. An upload and an upgrade carry no JSON body
// and pass as they are.
func newSecrets(Deps) (Middleware, error) {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			state := From(r)
			if state.Body == nil || !state.Identity.Key.RedactsSecrets() {
				next.ServeHTTP(w, r)
				return
			}
			redacted, err := redactPrompt(state.Body)
			if err != nil {
				Deny(w, r, domain.Deny(http.StatusBadRequest, "request body could not be checked for secrets"))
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

// promptFields are the top-level fields that carry what the model reads, on either surface. Tool
// definitions, metadata and settings are not among them and are never opened.
var promptFields = []string{"messages", "input", "system", "instructions", "prompt"}

// redactPrompt replaces the secrets in a body's prompt fields and names the formats it replaced,
// sorted. Only a field that held one is rewritten.
func redactPrompt(body transform.Body) ([]string, error) {
	found := map[string]bool{}
	for _, field := range promptFields {
		raw, sent := body[field]
		if !sent {
			continue
		}
		walk := textWalk{raw: raw}
		if err := walk.run(keyed.under(field)); err != nil {
			return nil, err
		}
		if walk.out != nil {
			body[field] = walk.rewritten()
		}
		for _, label := range walk.labels {
			found[label] = true
		}
	}
	return slices.Sorted(maps.Keys(found)), nil
}
