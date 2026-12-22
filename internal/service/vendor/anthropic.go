package vendor

import "github.com/frappe/pathway/internal/domain"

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

// BilledPasses: a compaction summary is a model call of its own, billed at the model's rates and
// listed under `usage.iterations` alone. The top level leaves it out: 675 input and 386 output
// tokens beside a pass of 52,858 and 608 at a threshold, and zero beside one of 161 and 372 when
// the summary was all the request asked for (2026-12-22, Claude Sonnet 5.5). No other entry: a
// `message` is the top level already, and an advisor's is another model's.
func (anthropic) BilledPasses() []string { return []string{"compaction"} }
