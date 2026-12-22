package domain

import "testing"

func TestParseUsageOpenAI(t *testing.T) {
	raw := []byte(`{"id":"x","usage":{"prompt_tokens":12,"completion_tokens":8,"total_tokens":20}}`)
	u, ok := ParseUsage(raw)
	if !ok || u.Prompt != 12 || u.Completion != 8 || u.Total != 20 || u.Cached != 0 {
		t.Fatalf("got %+v ok=%v (Cached must default 0 when no details)", u, ok)
	}
}

func TestParseUsageCachedTokens(t *testing.T) {
	// Live vLLM shape (--enable-prompt-tokens-details): cached_tokens is a subset of
	// prompt_tokens and already inside total_tokens.
	raw := []byte(`{"usage":{"prompt_tokens":617,"completion_tokens":5,"total_tokens":622,"prompt_tokens_details":{"cached_tokens":608,"multimodal_tokens":null}}}`)
	u, ok := ParseUsage(raw)
	if !ok || u.Prompt != 617 || u.Total != 622 || u.Cached != 608 {
		t.Fatalf("got %+v ok=%v (want Cached=608 ⊆ Prompt=617, in Total=622)", u, ok)
	}
}

func TestParseUsageCachedNullDetails(t *testing.T) {
	// Flag off (or field absent) → prompt_tokens_details null → Cached stays 0.
	raw := []byte(`{"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12,"prompt_tokens_details":null}}`)
	u, ok := ParseUsage(raw)
	if !ok || u.Cached != 0 {
		t.Fatalf("got %+v ok=%v (want Cached=0)", u, ok)
	}
}

func TestParseUsageAnthropic(t *testing.T) {
	// Anthropic non-streaming: input_tokens/output_tokens, no total.
	raw := []byte(`{"type":"message","usage":{"input_tokens":30,"output_tokens":5}}`)
	u, ok := ParseUsage(raw)
	if !ok || u.Prompt != 30 || u.Completion != 5 || u.Total != 35 {
		t.Fatalf("got %+v ok=%v (total should derive as 35)", u, ok)
	}
}

func TestParseUsageAnthropicCache(t *testing.T) {
	// Live vLLM native /v1/messages shape (gateway → vLLM direct, no LiteLLM):
	// input_tokens EXCLUDES cache; cache_read is separate; no total_tokens. We fold
	// cache back in so Prompt=617, Total=622, Cached=608 — same as the OpenAI shape.
	raw := []byte(`{"usage":{"input_tokens":9,"output_tokens":5,"cache_creation_input_tokens":0,"cache_read_input_tokens":608}}`)
	u, ok := ParseUsage(raw)
	if !ok || u.Prompt != 617 || u.Completion != 5 || u.Total != 622 || u.Cached != 608 {
		t.Fatalf("got %+v ok=%v (want Prompt=617 Total=622 Cached=608)", u, ok)
	}
	// billable = Total - Cached must equal the non-cached input + output.
	if u.Total-u.Cached != 14 {
		t.Fatalf("billable %d, want 14", u.Total-u.Cached)
	}
}

func TestParseUsageAnthropicCacheCreation(t *testing.T) {
	// cache_creation is a WRITE: counts in Prompt/Total (billed) but NOT credited.
	raw := []byte(`{"usage":{"input_tokens":10,"output_tokens":2,"cache_creation_input_tokens":100,"cache_read_input_tokens":0}}`)
	u, ok := ParseUsage(raw)
	if !ok || u.Prompt != 110 || u.Total != 112 || u.Cached != 0 {
		t.Fatalf("got %+v ok=%v (want Prompt=110 Total=112 Cached=0)", u, ok)
	}
}

func TestParseUsageBareObject(t *testing.T) {
	// The usage object itself, not wrapped.
	raw := []byte(`{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}`)
	u, ok := ParseUsage(raw)
	if !ok || u.Total != 3 {
		t.Fatalf("got %+v ok=%v", u, ok)
	}
}

func TestParseUsageNoUsage(t *testing.T) {
	// A streaming chunk before the final usage frame.
	raw := []byte(`{"choices":[{"delta":{"content":"hi"}}]}`)
	if _, ok := ParseUsage(raw); ok {
		t.Fatal("expected ok=false when no token fields present")
	}
}

func TestParseUsageTruncatedBody(t *testing.T) {
	// What the tee hands over for a body past its carry limit: the front is gone, so this is no
	// longer a document, but the usage object at the tail is whole.
	raw := []byte(`lo"},"finish_reason":"stop"}],"usage":{"prompt_tokens":617,"completion_tokens":5,"total_tokens":622,"prompt_tokens_details":{"cached_tokens":608}},"prompt_logprobs":null}`)
	u, ok := ParseUsage(raw)
	if !ok || u.Prompt != 617 || u.Completion != 5 || u.Total != 622 || u.Cached != 608 {
		t.Fatalf("got %+v ok=%v (a truncated body must not bill as zero)", u, ok)
	}
}

func TestParseUsageTruncatedAnthropicBody(t *testing.T) {
	raw := []byte(`"}],"stop_reason":"end_turn","usage":{"input_tokens":9,"output_tokens":5,"cache_creation_input_tokens":0,"cache_read_input_tokens":608}}`)
	u, ok := ParseUsage(raw)
	if !ok || u.Prompt != 617 || u.Total != 622 || u.Cached != 608 {
		t.Fatalf("got %+v ok=%v (want the Anthropic fold: Prompt=617 Total=622 Cached=608)", u, ok)
	}
}

func TestParseUsageSkipsAUsageThatIsNotTheKey(t *testing.T) {
	// A token whose text is "usage" is a string VALUE after the real key, and an escaped one inside
	// a string never matches at all. Neither may shadow the object.
	raw := []byte(`t":"say \"usage\": now"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7},"prompt_logprobs":[{"token":"usage"}]}`)
	u, ok := ParseUsage(raw)
	if !ok || u.Total != 7 {
		t.Fatalf("got %+v ok=%v (want Total=7)", u, ok)
	}
}

func TestParseUsageNested(t *testing.T) {
	// A whole document whose usage sits a level down is read the same way as a truncated one.
	raw := []byte(`data: {"type":"response.completed","response":{"output":[],"usage":{"input_tokens":30,"output_tokens":5,"total_tokens":35}}}`)
	u, ok := ParseUsage(raw)
	if !ok || u.Prompt != 30 || u.Completion != 5 || u.Total != 35 {
		t.Fatalf("got %+v ok=%v", u, ok)
	}
}

func TestParseUsageTruncatedWithoutUsage(t *testing.T) {
	for _, raw := range []string{
		`lo"},"finish_reason":"stop"}],"usage":null}`,
		`lo"},"finish_reason":"stop"}]}`,
		`"}],"usage":{"prompt_tok`,
	} {
		if u, ok := ParseUsage([]byte(raw)); ok {
			t.Errorf("%s: got %+v, want ok=false", raw, u)
		}
	}
}

func TestParseUsageGarbage(t *testing.T) {
	if _, ok := ParseUsage([]byte("not json")); ok {
		t.Fatal("expected ok=false on invalid json")
	}
}

// The cache writes, split by TTL, come off the Anthropic shape with or without the nested
// breakdown; the hour bucket can never exceed the writes it is part of.
func TestParseUsageAnthropicCacheWrites(t *testing.T) {
	cases := []struct {
		name         string
		raw          string
		write, hour  int
		prompt, read int
	}{
		{"nested breakdown", `{"usage":{"input_tokens":10,"output_tokens":2,"cache_read_input_tokens":30,` +
			`"cache_creation_input_tokens":20,"cache_creation":{"ephemeral_5m_input_tokens":15,"ephemeral_1h_input_tokens":5}}}`,
			20, 5, 60, 30},
		{"no breakdown", `{"usage":{"input_tokens":10,"output_tokens":2,"cache_read_input_tokens":30,"cache_creation_input_tokens":20}}`,
			20, 0, 60, 30},
		{"hour bucket clamped to the writes", `{"usage":{"input_tokens":10,"output_tokens":2,"cache_read_input_tokens":0,` +
			`"cache_creation_input_tokens":20,"cache_creation":{"ephemeral_1h_input_tokens":99}}}`,
			20, 20, 30, 0},
		// A creation-only object used to fall into the OpenAI branch and lose the fold.
		{"creation without read still folds", `{"usage":{"input_tokens":10,"output_tokens":2,"cache_creation_input_tokens":20}}`,
			20, 0, 30, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u, ok := ParseUsage([]byte(tc.raw))
			if !ok || u.CacheWrite != tc.write || u.CacheWrite1h != tc.hour || u.Prompt != tc.prompt || u.Cached != tc.read {
				t.Fatalf("got %+v ok=%v, want write=%d hour=%d prompt=%d cached=%d", u, ok, tc.write, tc.hour, tc.prompt, tc.read)
			}
			if u.Completion != 2 || u.Total != tc.prompt+2 {
				t.Fatalf("got %+v, want completion 2 and total %d", u, tc.prompt+2)
			}
		})
	}
}

// Anthropic bills a compaction summary as a pass of its own, listed under `iterations` and left out
// of the top-level counts, which are zero when the summary is all the request asked for. Only the
// kinds the vendor names are added. The usage objects are Claude Sonnet 5.5's own, 2026-12-22, but
// for the one written to show the cache.
func TestAPassTheVendorBillsApartIsAddedToTheUsage(t *testing.T) {
	const noCache = `"cache_read_input_tokens":0,"cache_creation_input_tokens":0,` +
		`"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":0}`
	compaction := []string{"compaction"}
	const onDemand = `data: {"type":"message_delta","usage":{"input_tokens":0,"cache_creation_input_tokens":0,` +
		`"cache_read_input_tokens":0,"output_tokens":0,"iterations":[` +
		`{"input_tokens":161,"output_tokens":372,` + noCache + `,"type":"compaction"}]}}`
	for name, tc := range map[string]struct {
		first, last string
		kinds       []string
		want        Usage
	}{
		"at a threshold: the summary beside the answer": {
			`data: {"type":"message_start","message":{"usage":{"input_tokens":52858,` + noCache + `,"output_tokens":8}}}`,
			`data: {"type":"message_delta","usage":{"input_tokens":675,"cache_creation_input_tokens":0,` +
				`"cache_read_input_tokens":0,"output_tokens":386,"output_tokens_details":{"thinking_tokens":273},"iterations":[` +
				`{"input_tokens":52858,"output_tokens":608,` + noCache + `,"type":"compaction"},` +
				`{"input_tokens":675,"output_tokens":386,` + noCache + `,"type":"message"}]}}`,
			compaction, Usage{Prompt: 53533, Completion: 994, Total: 54527},
		},
		"on demand: a top level of zero": {
			`data: {"type":"message_start","message":{"usage":{"input_tokens":0,` + noCache + `,"output_tokens":0}}}`,
			onDemand, compaction, Usage{Prompt: 161, Completion: 372, Total: 533},
		},
		"a vendor that bills no pass apart: the top level alone": {
			"", onDemand, nil, Usage{},
		},
		"a whole answer, the summary read from and written to the cache": {
			"", `{"usage":{"input_tokens":10,"output_tokens":2,"cache_read_input_tokens":30,"cache_creation_input_tokens":0,` +
				`"iterations":[{"type":"compaction","input_tokens":100,"output_tokens":40,"cache_read_input_tokens":500,` +
				`"cache_creation_input_tokens":20,"cache_creation":{"ephemeral_5m_input_tokens":15,"ephemeral_1h_input_tokens":5}},` +
				`{"type":"message","input_tokens":10,"output_tokens":2,"cache_read_input_tokens":30}]}}`,
			compaction, Usage{Prompt: 660, Completion: 42, Total: 702, Cached: 530, CacheWrite: 20, CacheWrite1h: 5},
		},
		"an advisor's pass is another model's and is not added": {
			"", `{"usage":{"input_tokens":2411,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":200,` +
				`"iterations":[{"input_tokens":1015,"output_tokens":26,"type":"message"},` +
				`{"input_tokens":2620,"output_tokens":415,"type":"advisor_message","model":"claude-opus-5-5"},` +
				`{"input_tokens":1396,"output_tokens":174,"type":"message"}]}}`,
			compaction, Usage{Prompt: 2411, Completion: 200, Total: 2611},
		},
		"iterations that are not a list": {
			"", `{"usage":{"input_tokens":7,"output_tokens":3,"iterations":"none"}}`,
			compaction, Usage{Prompt: 7, Completion: 3, Total: 10},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, ok := ParseUsage([]byte(tc.last))
			if tc.first != "" {
				got, ok = ParseSplitUsage([]byte(tc.first), []byte(tc.last))
			}
			got.AddPasses([]byte(tc.last), tc.kinds)
			if !ok || got != tc.want {
				t.Errorf("got %+v ok=%v, want %+v", got, ok, tc.want)
			}
		})
	}
}

// A transcription's usage is a duration: the seconds land and no token field is invented, off
// the usage object vLLM and whisper-1 send or the top-level float a verbose_json body carries.
func TestParseUsageDuration(t *testing.T) {
	for name, raw := range map[string]string{
		"usage object":    `{"text":"hi","usage":{"type":"duration","seconds":12}}`,
		"bare object":     `{"type":"duration","seconds":12}`,
		"verbose_json":    `{"task":"transcribe","duration":11.2,"text":"hi","segments":[]}`,
		"streamed object": `data: {"type":"transcript.text.done","text":"hi","usage":{"type":"duration","seconds":12}}`,
	} {
		t.Run(name, func(t *testing.T) {
			u, ok := ParseUsage([]byte(raw))
			if !ok || u.Seconds != 12 {
				t.Fatalf("got %+v ok=%v, want Seconds=12", u, ok)
			}
			if u.Prompt != 0 || u.Completion != 0 || u.Total != 0 {
				t.Fatalf("got %+v, want no token fields", u)
			}
		})
	}
}

// Token-shaped transcription usage prices as tokens, and a body with neither is still no usage.
func TestParseUsageDurationDoesNotShadowTokens(t *testing.T) {
	u, ok := ParseUsage([]byte(`{"duration":3.5,"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`))
	if !ok || u.Total != 3 || u.Seconds != 0 {
		t.Fatalf("got %+v ok=%v", u, ok)
	}
	if _, ok := ParseUsage([]byte(`{"text":"hi"}`)); ok {
		t.Fatal("usage found in a body with no usage")
	}
}

// The last usage line of a response is the upstream's running total: a prompt counter it carries
// replaces the first line's, one it leaves out keeps the first's, and a last line that counts no
// prompt leaves the first's whole. The Morph, DeepSeek and Baseten lines were measured 2026-12-02.
func TestParseSplitUsage(t *testing.T) {
	const anthropicStart = `data: {"type":"message_start","message":{"usage":{"input_tokens":66,` +
		`"cache_read_input_tokens":2,"cache_creation_input_tokens":5,` +
		`"cache_creation":{"ephemeral_5m_input_tokens":2,"ephemeral_1h_input_tokens":3},"output_tokens":1}}}`
	for name, tc := range map[string]struct {
		first, last string
		want        Usage
	}{
		"anthropic: the prompt on the first line, the output on the last": {
			anthropicStart, `data: {"type":"message_delta","usage":{"output_tokens":26}}`,
			Usage{Prompt: 73, Completion: 26, Total: 99, Cached: 2, CacheWrite: 5, CacheWrite1h: 3},
		},
		"a last line whose prompt counters are all zero": {
			anthropicStart,
			`data: {"type":"message_delta","usage":{"input_tokens":0,"cache_read_input_tokens":0,"output_tokens":26}}`,
			Usage{Prompt: 73, Completion: 26, Total: 99, Cached: 2, CacheWrite: 5, CacheWrite1h: 3},
		},
		"a last line that carries input_tokens alone": {
			anthropicStart, `data: {"type":"message_delta","usage":{"input_tokens":70,"output_tokens":26}}`,
			Usage{Prompt: 77, Completion: 26, Total: 103, Cached: 2, CacheWrite: 5, CacheWrite1h: 3},
		},
		"a prompt that grew after the first line (a tool run by the vendor)": {
			`data: {"type":"message_start","message":{"usage":{"input_tokens":2679,` +
				`"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":3}}}`,
			`data: {"type":"message_delta","usage":{"input_tokens":10682,"cache_creation_input_tokens":0,` +
				`"cache_read_input_tokens":0,"output_tokens":510}}`,
			Usage{Prompt: 10682, Completion: 510, Total: 11192},
		},
		"morph: a first line that is an estimate and reads high": {
			`data: {"type":"message_start","message":{"usage":{"input_tokens":9813,"output_tokens":0}}}`,
			`data: {"type":"message_delta","usage":{"input_tokens":79,"output_tokens":64,` +
				`"cache_read_input_tokens":2752,"cache_creation_input_tokens":0}}`,
			Usage{Prompt: 2831, Completion: 64, Total: 2895, Cached: 2752},
		},
		"morph: a first line that is an estimate and reads low": {
			`data: {"type":"message_start","message":{"usage":{"input_tokens":4698,"output_tokens":0}}}`,
			`data: {"type":"message_delta","usage":{"input_tokens":195,"output_tokens":18,` +
				`"cache_read_input_tokens":8704,"cache_creation_input_tokens":0}}`,
			Usage{Prompt: 8899, Completion: 18, Total: 8917, Cached: 8704},
		},
		"a first line with the whole prompt, the cache read split out on the last": {
			`data: {"type":"message_start","message":{"usage":{"input_tokens":20532,` +
				`"cache_read_input_tokens":0,"output_tokens":0}}}`,
			`data: {"type":"message_delta","usage":{"input_tokens":0,"output_tokens":7,"cache_read_input_tokens":20532}}`,
			Usage{Prompt: 20532, Completion: 7, Total: 20539, Cached: 20532},
		},
		"deepseek: both lines whole": {
			`data: {"type":"message_start","message":{"usage":{"input_tokens":159,` +
				`"cache_creation_input_tokens":0,"cache_read_input_tokens":2688,"output_tokens":0}}}`,
			`data: {"type":"message_delta","usage":{"input_tokens":159,"cache_creation_input_tokens":0,` +
				`"cache_read_input_tokens":2688,"output_tokens":13}}`,
			Usage{Prompt: 2847, Completion: 13, Total: 2860, Cached: 2688},
		},
		"baseten: both lines whole": {
			`data: {"type":"message_start","message":{"usage":{"input_tokens":2831,"output_tokens":1,` +
				`"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}`,
			`data: {"type":"message_delta","usage":{"input_tokens":2831,"output_tokens":10,` +
				`"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}`,
			Usage{Prompt: 2831, Completion: 10, Total: 2841},
		},
		"usage on every chunk of a chat stream": {
			`data: {"choices":[],"usage":{"prompt_tokens":20,"completion_tokens":1,"total_tokens":21}}`,
			`data: {"choices":[],"usage":{"prompt_tokens":20,"completion_tokens":50,"total_tokens":70,` +
				`"prompt_tokens_details":{"cached_tokens":16}}}`,
			Usage{Prompt: 20, Completion: 50, Total: 70, Cached: 16},
		},
		"a first line with nothing to read": {
			`data: {"choices":[{"delta":{"content":"hi"}}],"usage":null}`,
			`data: {"choices":[],"usage":{"prompt_tokens":9,"completion_tokens":3,"total_tokens":12}}`,
			Usage{Prompt: 9, Completion: 3, Total: 12},
		},
		"a stream that ended before its last line": {
			`data: {"type":"message_start","message":{"usage":{"input_tokens":9813,"output_tokens":0}}}`, ``,
			Usage{Prompt: 9813, Total: 9813},
		},
		"one usage line": {
			``, `{"usage":{"prompt_tokens":9,"completion_tokens":3,"total_tokens":12}}`,
			Usage{Prompt: 9, Completion: 3, Total: 12},
		},
	} {
		if got, ok := ParseSplitUsage([]byte(tc.first), []byte(tc.last)); !ok || got != tc.want {
			t.Errorf("%s: got %+v ok=%v, want %+v", name, got, ok, tc.want)
		}
	}
	if _, ok := ParseSplitUsage([]byte(`{"usage":null}`), []byte(`{"text":"hi"}`)); ok {
		t.Error("usage found where neither line carries one")
	}
}

// OpenAI reports a cache write inside prompt_tokens, beside the cached read.
func TestParseUsageOpenAICacheWrite(t *testing.T) {
	raw := []byte(`{"usage":{"prompt_tokens":300,"completion_tokens":8,"total_tokens":308,` +
		`"prompt_tokens_details":{"cached_tokens":200,"cache_write_tokens":80}}}`)
	u, ok := ParseUsage(raw)
	if !ok || u.Prompt != 300 || u.Cached != 200 || u.CacheWrite != 80 || u.CacheWrite1h != 0 || u.Total != 308 {
		t.Fatalf("got %+v ok=%v (want CacheWrite=80 ⊆ Prompt=300)", u, ok)
	}
}
