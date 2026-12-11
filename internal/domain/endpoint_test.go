package domain

import (
	"encoding/json"
	"slices"
	"testing"
)

// A model is just a name in the route table, so nothing but what it gives distinguishes an ASR
// container from a chat engine. These are the rules that keep a transcription off a chat model.

func TestServes(t *testing.T) {
	chat, pooling, asr := []string{"text"}, []string{"embeddings"}, []string{"transcription"}
	for _, c := range []struct {
		outputs []string
		path    string
		want    bool
		why     string
	}{
		{chat, "/v1/chat/completions", true, "the ordinary case"},
		{chat, "/v1/completions", true, "legacy completions is unclaimed"},
		{[]string{"text", "image"}, "/v1/chat/completions", true, "a model that also draws still talks"},
		{pooling, "/v1/embeddings", true, ""},
		{asr, "/v1/audio/transcriptions", true, ""},
		{asr, "/v1/audio/translations", true, ""},

		{chat, "/v1/audio/transcriptions", false, "a chat engine would 404 this after a round trip"},
		{chat, "/v1/embeddings", false, "nor is it a pooling model"},
		{asr, "/v1/chat/completions", false, "an ASR box cannot hold a conversation"},
		{pooling, "/v1/chat/completions", false, ""},
		{[]string{"image"}, "/v1/chat/completions", false, "a model that only draws gives no text"},

		// /v1/messages is the same request as /v1/chat/completions in Anthropic's spelling, so it
		// asks for the same output.
		{chat, "/v1/messages", true, ""},
		{pooling, "/v1/messages", false, "a pooling model cannot hold a conversation either way"},
		{asr, "/v1/messages", false, ""},

		// Generosity is deliberate: this refuses only a path some output has claimed.
		{chat, "/v1/rerank", true, "engines serve more than the OpenAI core"},
		{asr, "/tokenize", true, "an unclaimed path is nobody's to refuse"},
		{pooling, "/v1/score", true, ""},

		// Never take traffic away from a model that declares nothing.
		{nil, "/v1/audio/transcriptions", true, "nothing declared = a control plane predating the lists"},
		{[]string{}, "/v1/chat/completions", true, "an empty list is nothing declared"},

		{asr, "/v1/audio/transcriptions/", true, "a trailing slash is the same endpoint"},
	} {
		if got := Serves(c.outputs, c.path); got != c.want {
			t.Errorf("Serves(%v, %q) = %v, want %v — %s", c.outputs, c.path, got, c.want, c.why)
		}
	}
}

// What a request carries is read off its content parts, in either surface's spelling, and a model
// is held to it only when it has said what it takes.
func TestSentInputsAndTakes(t *testing.T) {
	for _, c := range []struct {
		body string
		want []string
		why  string
	}{
		{`{"messages":[{"content":"hi"}]}`, nil, "a string is text"},
		{`{"messages":[{"content":[{"type":"text","text":"hi"}]}]}`, nil, "every model takes text"},
		{`{"messages":[{"content":[{"type":"image_url","image_url":{"url":"u"}}]}]}`, []string{"image"}, "OpenAI's image"},
		{`{"messages":[{"content":[{"type":"image"},{"type":"image"},{"type":"document"},{"type":"input_audio"}]}]}`,
			[]string{"image", "file"}, "Anthropic's, each word once; a clip is not looked for yet"},
		{`{"messages":[{"content":[{"type":"file","file":{"file_data":"data:application/pdf;base64,JVBERi0="}}]}]}`, []string{"file"}, "OpenAI's file"},
		{`{"messages":[{"content":[{"type":"tool_result","content":[{"type":"image"}]}]}]}`,
			[]string{"image"}, "a tool result's own parts are sent too"},
		{`{"messages":[{"content":[{"type":"tool_result","content":[{"type":"document",` +
			`"source":{"type":"content","content":[{"type":"text"},{"type":"image"}]}}]}]}]}`,
			[]string{"file", "image"}, "so are the parts an Anthropic document is built of"},
		{`{"messages":[{"content":[{"type":"text","source":"odd"},{"type":"image_url"}]}]}`,
			[]string{"image"}, "one odd part does not hide the rest"},
		{`{"messages":[{"content":[{"type":"tool_use","input":{"type":"image"}}]}]}`, nil, "a tool call's input is not a part"},
		{`{"input":"hi"}`, nil, "no messages"},
		{`not json`, nil, "unreadable is the upstream's to refuse"},
	} {
		if got := SentInputs(fields(c.body)); !slices.Equal(got, c.want) {
			t.Errorf("SentInputs(%s) = %v, want %v — %s", c.body, got, c.want, c.why)
		}
	}

	for _, c := range []struct {
		inputs, sent []string
		want         bool
		why          string
	}{
		{nil, []string{"image"}, true, "nothing declared = unrestricted"},
		{[]string{"text"}, nil, true, "a text request goes anywhere"},
		{[]string{"text", "image"}, []string{"image"}, true, ""},
		{[]string{"text"}, []string{"image"}, false, "a text-only model sent an image"},
		{[]string{"text", "image"}, []string{"image", "audio"}, false, "every part must be taken"},
	} {
		if got := Takes(c.inputs, c.sent); got != c.want {
			t.Errorf("Takes(%v, %v) = %v, want %v — %s", c.inputs, c.sent, got, c.want, c.why)
		}
	}
}

// What a request asks a tool by is read off the body the way a vendor reads it, and a route is
// held to its denied list only.
func TestSentToolsAndRefuses(t *testing.T) {
	for _, c := range []struct {
		body string
		want []string
		why  string
	}{
		{`{"model":"m","tools":[{"type":"function","function":{"name":"f"}}]}`,
			[]string{"model", "tools", "function"}, "the fields, then each tool's type"},
		{`{"tools":[{"name":"a","input_schema":{}},{"type":"custom","name":"b"}]}`,
			[]string{"tools", "custom"}, "an untyped tool names nothing"},
		{`{"tools":[{"type":"web_search_20250305","name":"web_search"},{"type":"web_search_20250305"}]}`,
			[]string{"tools", "web_search_20250305"}, "each type once"},
		{`{"tools":[{"type":"web_search_20250305","Type":"function"}]}`,
			[]string{"tools", "web_search_20250305"}, "the exact key, as a vendor reads it; not Go's case-folded match"},
		{`{"tools":[{"type":"web_search_20250305"}]}`,
			[]string{"tools", "web_search_20250305"}, "unescaped, as a vendor reads it"},
		{`{"web_search_options":{},"model":"m"}`, []string{"model", "web_search_options"}, "a top-level field is a name too"},
		{`{"tools":"none"}`, []string{"tools"}, "a tools that is not a list names no tool"},
		{`{"tools":["x",{"type":5},{"type":"bash_20250124"}]}`,
			[]string{"tools", "bash_20250124"}, "an odd entry does not hide the rest"},
		{``, nil, "no body"},
		{`not json`, nil, "unreadable is the upstream's to refuse"},
	} {
		if got := SentTools(fields(c.body)); !slices.Equal(got, c.want) {
			t.Errorf("SentTools(%s) = %v, want %v — %s", c.body, got, c.want, c.why)
		}
	}

	for _, c := range []struct {
		denied, sent []string
		want         string
		why          string
	}{
		{nil, []string{"tools", "web_search_20250305"}, "", "nothing denied = runs everything"},
		{[]string{"web_search_20250305"}, []string{"model", "tools", "function"}, "", "a function tool is the caller's"},
		{[]string{"web_search_20250305"}, []string{"tools", "web_search_20250305"}, "web_search_20250305", ""},
		{[]string{"mcp_servers", "container"}, []string{"container", "mcp_servers", "model"}, "container", "the first name sent"},
	} {
		if got := Refuses(c.denied, c.sent); got != c.want {
			t.Errorf("Refuses(%v, %v) = %q, want %q — %s", c.denied, c.sent, got, c.want, c.why)
		}
	}
}

func TestSentEffortsAndLacks(t *testing.T) {
	for _, c := range []struct {
		body string
		want []string
		why  string
	}{
		{`{"model":"m","reasoning_effort":"high"}`, []string{"high"}, "chat"},
		{`{"reasoning":{"effort":"low","summary":"auto"}}`, []string{"low"}, "the Responses shape"},
		{`{"output_config":{"effort":"max"},"thinking":{"type":"adaptive"}}`, []string{"max"}, "Anthropic"},
		{`{"reasoning_effort":"high","reasoning":{"effort":"high"}}`, []string{"high"}, "each once"},
		{`{"reasoning_effort":25}`, nil, "an integer budget is the upstream's to judge"},
		{`{"model":"m","messages":[]}`, nil, "no effort named"},
		{`not json`, nil, "unreadable is the upstream's to refuse"},
	} {
		if got := SentEfforts(fields(c.body)); !slices.Equal(got, c.want) {
			t.Errorf("SentEfforts(%s) = %v, want %v — %s", c.body, got, c.want, c.why)
		}
	}

	low := []string{"none", "low", "high"}
	for _, c := range []struct {
		takes, sent []string
		want        string
		why         string
	}{
		{nil, []string{"max"}, "", "a model that lists nothing takes everything"},
		{low, nil, "", "a request that names no effort passes"},
		{low, []string{"low"}, "", ""},
		{low, []string{"low", "max"}, "max", "the first one lacking"},
	} {
		if got := Lacks(c.takes, c.sent); got != c.want {
			t.Errorf("Lacks(%v, %v) = %q, want %q — %s", c.takes, c.sent, got, c.want, c.why)
		}
	}
}

// A vendor is a closed set: only its own chat dialect exists there, so anything else is our 404
// rather than a round trip that comes back as theirs. The engine table is generous for the
// opposite reason — an engine serves more than we have written down.
func TestServesRoute(t *testing.T) {
	vendor := Route{Kind: "provider", OutputModalities: []string{"text"}, Dialect: DialectAnthropic}
	openaiVendor := Route{Kind: "provider", OutputModalities: []string{"text"}, Dialect: DialectOpenAI}
	blankVendor := Route{Kind: "provider", OutputModalities: []string{"text"}}
	engine := Route{Kind: "direct", OutputModalities: []string{"text"}}
	poolingVendor := Route{Kind: "provider", OutputModalities: []string{"embeddings"}, Dialect: DialectOpenAI}
	unsaidVendor := Route{Kind: "provider", Dialect: DialectOpenAI}

	for _, c := range []struct {
		name    string
		route   Route
		dialect string
		path    string
		want    bool
		why     string
	}{
		{"vendor", vendor, DialectAnthropic, "/v1/messages", true, "the surface the dialect exists for"},
		{"vendor", vendor, DialectAnthropic, "/v1/messages/count_tokens", false, "no surface for it"},
		{"vendor", vendor, DialectAnthropic, "/v1/messages/", true, "a trailing slash is the same endpoint"},
		{"vendor", vendor, DialectOpenAI, "/v1/chat/completions", false, "nothing translates"},
		{"vendor", vendor, DialectOpenAI, "/v1/embeddings", false, "nothing translates"},
		{"vendor", vendor, DialectOpenAI, "/v1/rerank", false, "unclaimed is allowed on an engine and refused on a vendor"},
		{"vendor", vendor, DialectOpenAI, "/tokenize", false, ""},

		{"openai-vendor", openaiVendor, DialectOpenAI, "/v1/chat/completions", true, ""},
		{"openai-vendor", openaiVendor, DialectOpenAI, "/v1/completions", false, "legacy completions is not a surface"},
		{"openai-vendor", openaiVendor, DialectAnthropic, "/v1/messages", false, "nothing translates"},
		{"openai-vendor", openaiVendor, DialectOpenAI, "/v1/embeddings", false, "a text vendor is held to what it gives, as an engine is"},

		{"pooling-vendor", poolingVendor, DialectOpenAI, "/v1/embeddings", true, "the surface a vendor's embeddings answer on"},
		{"pooling-vendor", poolingVendor, DialectOpenAI, "/v1/chat/completions", false, "a pooling model cannot chat; known before the dial"},
		{"pooling-vendor", poolingVendor, DialectAnthropic, "/v1/messages", false, "nor on the other surface"},
		{"unsaid-vendor", unsaidVendor, DialectOpenAI, "/v1/embeddings", true, "nothing declared = unrestricted, as for an engine"},
		{"unsaid-vendor", unsaidVendor, DialectOpenAI, "/v1/rerank", false, "unrestricted in output, still a closed set of paths"},

		{"blank-vendor", blankVendor, DialectOpenAI, "/v1/chat/completions", false, "a vendor row without a dialect serves nothing"},
		{"blank-vendor", blankVendor, DialectAnthropic, "/v1/messages", false, ""},

		{"engine", engine, DialectOpenAI, "/v1/rerank", true, "engines still serve more than the OpenAI core"},
		{"engine", engine, DialectOpenAI, "/v1/chat/completions", true, ""},
		{"engine", engine, DialectAnthropic, "/v1/messages", true, "vLLM answers both dialects natively"},
		{"engine", engine, DialectOpenAI, "/v1/embeddings", false, "a text engine is still held to what it gives"},
	} {
		if got := ServesRoute(c.route, c.dialect, c.path); got != c.want {
			t.Errorf("ServesRoute(%s, %s, %q) = %v, want %v — %s", c.name, c.dialect, c.path, got, c.want, c.why)
		}
	}
}

// A row that lists its paths is judged by them and not by what the model gives: a gated path must
// be listed, one nobody gates passes as before, and a vendor is still held to its dialect.
func TestServesRouteByItsListedPaths(t *testing.T) {
	chat := []string{"/v1/chat/completions"}
	engine := Route{Kind: "direct", OutputModalities: []string{"text"}, Paths: chat}
	pooling := Route{Kind: "direct", OutputModalities: []string{"text"}, Paths: []string{"/v1/embeddings"}}
	vendor := Route{Kind: "provider", Dialect: DialectOpenAI, OutputModalities: []string{"embeddings"}, Paths: chat}

	for _, c := range []struct {
		name    string
		route   Route
		dialect string
		path    string
		want    bool
		why     string
	}{
		{"engine", engine, DialectOpenAI, "/v1/chat/completions", true, "listed"},
		{"engine", engine, DialectOpenAI, "/v1/chat/completions/", true, "a trailing slash is the same endpoint"},
		{"engine", engine, DialectAnthropic, "/v1/messages", false, "gated and not listed, though the model gives text"},
		{"engine", engine, DialectOpenAI, "/v1/embeddings", false, "gated and not listed"},
		{"engine", engine, DialectOpenAI, "/v1/rerank", true, "nobody gates it"},
		{"pooling", pooling, DialectOpenAI, "/v1/embeddings", true, "the list decides, not the outputs"},
		{"pooling", pooling, DialectOpenAI, "/v1/chat/completions", false, "text alone no longer serves chat"},
		{"vendor", vendor, DialectOpenAI, "/v1/chat/completions", true, "the list decides, not the outputs"},
		{"vendor", vendor, DialectOpenAI, "/v1/embeddings", false, "its dialect's path, not listed"},
		{"vendor", vendor, DialectAnthropic, "/v1/messages", false, "nothing translates"},
		{"vendor", vendor, DialectOpenAI, "/v1/rerank", false, "still a closed set of paths"},
	} {
		if got := ServesRoute(c.route, c.dialect, c.path); got != c.want {
			t.Errorf("ServesRoute(%s, %s, %q) = %v, want %v — %s", c.name, c.dialect, c.path, got, c.want, c.why)
		}
	}
}

// The model list of a dialect shows a row that speaks it on a path of that dialect's. A row that
// lists nothing shows wherever it speaks, as it always has.
func TestAnswersOn(t *testing.T) {
	for _, c := range []struct {
		name              string
		route             Route
		openai, anthropic bool
	}{
		{"engine, no paths", Route{Kind: "direct"}, true, true},
		{"engine, chat", Route{Kind: "direct", Paths: []string{"/v1/chat/completions"}}, true, false},
		{"engine, messages", Route{Kind: "direct", Paths: []string{"/v1/messages"}}, false, true},
		{"engine, both", Route{Kind: "direct", Paths: []string{"/v1/chat/completions", "/v1/messages"}}, true, true},
		{"engine, audio", Route{Kind: "direct", Paths: []string{"/v1/audio/transcriptions"}}, true, false},
		{"vendor, no paths", Route{Kind: "provider", Dialect: DialectAnthropic}, false, true},
		{"vendor, messages", Route{Kind: "provider", Dialect: DialectAnthropic, Paths: []string{"/v1/messages"}}, false, true},
	} {
		if got := c.route.AnswersOn(DialectOpenAI); got != c.openai {
			t.Errorf("%s on openai = %v, want %v", c.name, got, c.openai)
		}
		if got := c.route.AnswersOn(DialectAnthropic); got != c.anthropic {
			t.Errorf("%s on anthropic = %v, want %v", c.name, got, c.anthropic)
		}
	}
}

// A route pushed before the vendor split has no Kind, and must keep being read as one of ours.
func TestABlankKindIsStillAnEngine(t *testing.T) {
	if !ServesRoute(Route{OutputModalities: []string{"text"}}, DialectOpenAI, "/v1/rerank") {
		t.Error("a route with no kind was treated as a vendor")
	}
}

// fields is a test body as the body stage hands it on: decoded to its top-level fields, nil when
// it is not JSON.
func fields(body string) map[string]json.RawMessage {
	var decoded map[string]json.RawMessage
	_ = json.Unmarshal([]byte(body), &decoded)
	return decoded
}
