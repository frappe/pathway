package transform

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/frappe/pathway/internal/domain"
)

func row(field, value string, addIfAbsent bool) domain.BodyField {
	return domain.BodyField{Field: field, Value: json.RawMessage(value), AddIfAbsent: addIfAbsent}
}

// The row's value replaces what the caller sent, who is told; a row that adds when absent goes on a
// request without the field too, and nobody is told of that. Any other request is left as it came.
func TestARouteRowSetsItsBodyFields(t *testing.T) {
	for _, tc := range []struct {
		name, raw, want string
		rows            []domain.BodyField
		told            []string
	}{
		{"replaces", `{"inference_geo":"global"}`, `{"inference_geo":"us"}`, []domain.BodyField{row("inference_geo", `"us"`, true)}, []string{"inference_geo=us"}},
		{"adds", `{"max_tokens":16}`, `{"inference_geo":"us","max_tokens":16}`, []domain.BodyField{row("inference_geo", `"us"`, true)}, nil},
		{"the same value", `{"inference_geo":"us"}`, `{"inference_geo":"us"}`, []domain.BodyField{row("inference_geo", `"us"`, true)}, nil},
		{"replaces, never adds", `{"inference_geo":"global"}`, `{"inference_geo":"us"}`, []domain.BodyField{row("inference_geo", `"us"`, false)}, []string{"inference_geo=us"}},
		{"absent, never adds", `{"max_tokens":16}`, `{"max_tokens":16}`, []domain.BodyField{row("inference_geo", `"us"`, false)}, nil},
		{"not a string", `{"store":true}`, `{"store":false}`, []domain.BodyField{row("store", `false`, true)}, []string{"store=false"}},
		{"no rows", `{"max_tokens":16}`, `{"max_tokens":16}`, nil, nil},
	} {
		body, told := decode(t, tc.raw), []string{}
		changed, err := providerBody{}.Apply(Context{Set: tc.rows, Changed: &told}, body)
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := json.Marshal(body); string(got) != tc.want || changed != (tc.raw != tc.want) {
			t.Errorf("%s: body = %s changed=%v, want %s", tc.name, got, changed, tc.want)
		}
		if !slices.Equal(told, tc.told) {
			t.Errorf("%s: told %v, want %v", tc.name, told, tc.told)
		}
	}
}

// A price class the row sets is the operator's: neither drop takes it, whatever the caller sent,
// while one the row does not set is still dropped.
func TestTheDefaultChainKeepsWhatTheRowSets(t *testing.T) {
	rows := []domain.BodyField{row("inference_geo", `"us"`, true), row("service_tier", `"priority"`, false)}
	for _, tc := range []struct {
		raw, want string
		told      []string
	}{
		{`{"max_tokens":16}`, `{"inference_geo":"us","max_tokens":16}`, nil},
		{`{"max_tokens":16,"inference_geo":"global","service_tier":"auto","speed":"fast"}`, `{"inference_geo":"us","max_tokens":16,"service_tier":"priority"}`,
			[]string{"inference_geo=us", "service_tier=priority", "speed=default"}},
	} {
		body, told := decode(t, tc.raw), []string{}
		ctx := Context{Path: "/v1/messages", Provider: true, Vendor: "anthropic", Set: rows, Changed: &told}
		if _, err := chain(t, Default...).Apply(ctx, body); err != nil {
			t.Fatal(err)
		}
		if got, _ := json.Marshal(body); string(got) != tc.want {
			t.Errorf("%s: body = %s, want %s", tc.raw, got, tc.want)
		}
		if !slices.Equal(told, tc.told) {
			t.Errorf("%s: told %v, want %v", tc.raw, told, tc.told)
		}
	}
}

// First in the chain: the gateway's own `model` lands on top of whatever a row wrote there.
func TestTheGatewaysModelLandsOnTopOfARows(t *testing.T) {
	body := decode(t, `{"model":"anthropic/claude-sonnet-5-5"}`)
	ctx := Context{Path: "/v1/messages", Provider: true, UpstreamModel: "claude-sonnet-5-5", Set: []domain.BodyField{row("model", `"theirs"`, true)}}
	if _, err := chain(t, Default...).Apply(ctx, body); err != nil || string(body["model"]) != `"claude-sonnet-5-5"` {
		t.Errorf("model = %s err=%v, want the route's upstream model", body["model"], err)
	}
}
