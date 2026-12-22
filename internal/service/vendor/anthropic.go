package vendor

import (
	"encoding/json"
	"strings"

	"github.com/bytedance/sonic"

	"github.com/frappe/pathway/internal/domain"
)

// AnthropicVersion is the one value Anthropic's required version header has had since 2023.
const AnthropicVersion = "2023-06-01"

// anthropic is Anthropic's own front, reached on its own shape only: the one front that requires
// `anthropic-version`. Every other Anthropic-shaped front gets the header from a row, if at all.
type anthropic struct{ base }

// Headers: the shape's, plus the version header Anthropic refuses a request without.
func (v anthropic) Headers(dialect, secret string) map[string]string {
	headers := v.base.Headers(dialect, secret)
	if dialect == domain.DialectAnthropic {
		headers["anthropic-version"] = AnthropicVersion
	}
	return headers
}

// Refuses: a compaction summary is a model call of its own, which Anthropic bills in
// `usage.iterations` alone: the top level, which an answer is metered off, leaves it out
// (2026-12-22, a threshold compaction: 52,858 input and 608 output tokens beside a top level of 675
// and 386). Asked for by a top-level `compaction`, or by a `compact_…` edit under
// `context_management`, whose other edits cost nothing and go through. Read by exact key, as
// domain.SentTools reads a tool's type.
func (anthropic) Refuses(body map[string]json.RawMessage) string {
	if _, sent := body["compaction"]; sent {
		return "compaction"
	}
	var management map[string]json.RawMessage
	_ = sonic.Unmarshal(body["context_management"], &management)
	var edits []map[string]json.RawMessage
	_ = sonic.Unmarshal(management["edits"], &edits)
	for _, edit := range edits {
		var kind string
		if sonic.Unmarshal(edit["type"], &kind) == nil && strings.HasPrefix(kind, "compact_") {
			return kind
		}
	}
	return ""
}
