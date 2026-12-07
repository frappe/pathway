package transform

import (
	"encoding/json"
	"slices"

	"github.com/bytedance/sonic"
)

func init() {
	Register(fallbackEffort{})
}

// fallbackEffort fits the request's reasoning effort to a fallback that does not list it: the
// model's own fallback effort when the control plane set one, else no effort, so the model runs at
// its default. The model asked for is never refitted: route refuses it. Before vendorfields, which
// reads whether the caller named an effort. The caller is told, by the field they sent.
type fallbackEffort struct{}

func (fallbackEffort) Name() string { return "fallbackeffort" }

// Every JSON path: chat, the Responses shape and messages each carry an effort.
func (fallbackEffort) Endpoints() []string { return nil }

func (fallbackEffort) Apply(ctx Context, body Body) (bool, error) {
	if !ctx.Fallback || len(ctx.Efforts) == 0 {
		return false, nil
	}
	changed := ctx.refit(body, "reasoning_effort", "reasoning_effort")
	for _, field := range []string{"reasoning", "output_config"} {
		var object map[string]json.RawMessage
		if sonic.Unmarshal(body[field], &object) != nil || !ctx.refit(object, "effort", field+".effort") {
			continue
		}
		changed = true
		if len(object) == 0 {
			delete(body, field)
		} else {
			body[field], _ = sonic.Marshal(object)
		}
	}
	return changed, nil
}

// refit replaces object[field] when it is an effort the model lacks, or removes it when the model
// has no fallback effort. A value that is not a string is not an effort word: left as sent.
func (ctx Context) refit(object map[string]json.RawMessage, field, name string) bool {
	var effort string
	if sonic.Unmarshal(object[field], &effort) != nil || effort == "" || slices.Contains(ctx.Efforts, effort) {
		return false
	}
	if ctx.FallbackEffort == "" {
		delete(object, field)
		ctx.tell(name + "=default")
		return true
	}
	object[field], _ = sonic.Marshal(ctx.FallbackEffort)
	ctx.tell(name + "=" + ctx.FallbackEffort)
	return true
}
