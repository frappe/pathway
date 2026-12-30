// Package guardrail checks a prompt against what the caller's team asked for, before the request
// is routed. Each guardrail is one file here, and Apply is the one place that runs them.
package guardrail

import (
	"github.com/frappe/pathway/internal/domain"
	"github.com/frappe/pathway/internal/service/transform"
)

// Apply runs the guardrails the key's team switched on over the body, rewriting it in place, and
// names what they replaced, sorted. An error is a refusal: the body could not be checked, and
// goes nowhere.
func Apply(key domain.KeyRecord, body transform.Body) ([]string, error) {
	if !key.RedactsSecrets() {
		return nil, nil
	}
	return redactPrompt(body)
}
