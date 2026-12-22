package transform

import (
	"bytes"
	"strings"
)

func init() {
	Register(providerBody{})
}

// providerBody writes the fields the route row sets (`body`): the row's value replaces the
// caller's, and a row that adds when absent puts it on a request without the field too. First in
// the chain, so a rewrite of the gateway's own (`model`, `stream_options`) lands on top of it.
type providerBody struct{}

func (providerBody) Name() string        { return "providerbody" }
func (providerBody) Endpoints() []string { return nil }

func (providerBody) Apply(ctx Context, body Body) (bool, error) {
	changed := false
	for _, set := range ctx.Set {
		sent, present := body[set.Field]
		if (!present && !set.AddIfAbsent) || bytes.Equal(sent, set.Value) {
			continue
		}
		body[set.Field] = set.Value
		changed = true
		// Only a caller who said otherwise is told: an added field is the account's, not theirs.
		if present {
			ctx.tell(set.Field + "=" + strings.Trim(string(set.Value), `"`))
		}
	}
	return changed, nil
}
