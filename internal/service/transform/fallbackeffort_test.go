package transform

import (
	"reflect"
	"slices"
	"testing"

	"github.com/bytedance/sonic"
)

// A fallback that lists its efforts is sent one it has: its fallback effort when it has one, else
// none at all. Whichever field the caller used is the one rewritten, and the one they are told of.
func TestAFallbackIsSentAnEffortItLists(t *testing.T) {
	listed := []string{"low", "high"}
	for _, c := range []struct {
		why      string
		ctx      Context
		body     string
		want     string
		told     []string
		rewrites bool
	}{
		{"chat, to the model's fallback effort", Context{Fallback: true, Efforts: listed, FallbackEffort: "high"},
			`{"model":"m","reasoning_effort":"max"}`, `{"model":"m","reasoning_effort":"high"}`,
			[]string{"reasoning_effort=high"}, true},
		{"no fallback effort: the effort goes", Context{Fallback: true, Efforts: listed},
			`{"model":"m","reasoning_effort":"max"}`, `{"model":"m"}`, []string{"reasoning_effort=default"}, true},
		{"the Responses shape keeps the rest of the object", Context{Fallback: true, Efforts: listed, FallbackEffort: "low"},
			`{"reasoning":{"effort":"none","summary":"auto"}}`, `{"reasoning":{"effort":"low","summary":"auto"}}`,
			[]string{"reasoning.effort=low"}, true},
		{"Anthropic, and an object left empty goes with it", Context{Fallback: true, Efforts: listed},
			`{"model":"m","output_config":{"effort":"max"}}`, `{"model":"m"}`, []string{"output_config.effort=default"}, true},
		{"an effort it lists is left", Context{Fallback: true, Efforts: listed, FallbackEffort: "high"},
			`{"reasoning_effort":"low"}`, `{"reasoning_effort":"low"}`, nil, false},
		{"no effort named", Context{Fallback: true, Efforts: listed, FallbackEffort: "high"},
			`{"model":"m"}`, `{"model":"m"}`, nil, false},
		{"an integer budget is the upstream's to judge", Context{Fallback: true, Efforts: listed, FallbackEffort: "high"},
			`{"reasoning_effort":25}`, `{"reasoning_effort":25}`, nil, false},
		{"a model that lists none takes any", Context{Fallback: true, FallbackEffort: "high"},
			`{"reasoning_effort":"max"}`, `{"reasoning_effort":"max"}`, nil, false},
		{"the model asked for is route's to refuse", Context{Efforts: listed, FallbackEffort: "high"},
			`{"reasoning_effort":"max"}`, `{"reasoning_effort":"max"}`, nil, false},
	} {
		var told []string
		c.ctx.Changed = &told
		body := decode(t, c.body)
		changed, err := fallbackEffort{}.Apply(c.ctx, body)
		got, _ := sonic.Marshal(body)
		var gotFields, wantFields map[string]any
		_ = sonic.Unmarshal(got, &gotFields)
		_ = sonic.Unmarshal([]byte(c.want), &wantFields)
		if err != nil || changed != c.rewrites || !reflect.DeepEqual(gotFields, wantFields) || !slices.Equal(told, c.told) {
			t.Errorf("%s: changed=%v err=%v body=%s told=%v, want %s told %v", c.why, changed, err, got, told, c.want, c.told)
		}
	}
}

// A field two transforms change is told once, as the upstream got it: a fallback's effort is
// removed, and OpenAI is then sent "none" beside tools.
func TestAFieldChangedTwiceIsToldOnceWithItsLastValue(t *testing.T) {
	var told []string
	ctx := Context{
		Path: "/v1/chat/completions", Provider: true, Vendor: "openai",
		Fallback: true, Efforts: []string{"none", "low"}, Changed: &told,
	}
	body := decode(t, `{"model":"m","reasoning_effort":"max","tools":[{"type":"function","function":{"name":"f"}}]}`)
	if _, err := chain(t, Default...).Apply(ctx, body); err != nil {
		t.Fatal(err)
	}
	if string(body["reasoning_effort"]) != `"none"` || !slices.Equal(told, []string{"reasoning_effort=none"}) {
		t.Errorf("sent reasoning_effort=%s, told %v, want none told once", body["reasoning_effort"], told)
	}
}

// Registered is not running, and vendorfields must see the refitted body: it reads whether the
// caller named an effort.
func TestFallbackEffortRunsByDefaultBeforeVendorFields(t *testing.T) {
	refit, vendor := slices.Index(Default, "fallbackeffort"), slices.Index(Default, "vendorfields")
	if refit < 0 || refit > vendor {
		t.Fatalf("default chain = %v, want fallbackeffort before vendorfields", Default)
	}
}
