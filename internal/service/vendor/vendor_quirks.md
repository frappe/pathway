# Vendor quirks the gateway fixes

A vendor sometimes refuses, or misreads, a request that is right for the shape it claims to speak.
Where the request can be rewritten without changing what the caller asked for, the gateway rewrites
it for that vendor only. This file is each such rewrite, with what the caller sent and what the
vendor gets.

- What the gateway knows of each vendor is one type per vendor, in the file of its name beside
  [`vendor.go`](vendor.go), registered in `known` under the vendor's name. The `Vendor` interface
  there lists everything a vendor may differ in, one method per rewrite; `base` is each as the
  shape says, and a vendor's type overrides only what it does differently.
- A vendor's type says what the vendor does; which of its models does otherwise is the control
  plane's to say, on the route row: `skip_quirks` names a rewrite by its method in snake case
  (`default_sampling`) and that model is not given it. Each vendor's type names the quirks it
  has (`Quirks`), which is what there is to switch off for its models; `vendor.QuirkNames()` is
  every name, and a push naming another is refused.
- The rewrites are run by the `vendorfields` and `streamusage` transforms in
  `internal/service/transform/`, in the order `vendor.RewriteChat` and `vendor.RewriteMessages`
  fix, and the headers set by `vendorAuth` in `internal/transport/http/middleware/vendor.go`.
- Every quirk here was measured through a gateway on the date given. What was seen and is *not*
  rewritten is in [README.md](README.md), "What each upstream was seen to do".
- A rewrite runs per attempt on the caller's own body, so a request that falls back to another
  vendor is written afresh for that one.
- A rewritten list (`tools`, `messages`) has its objects' keys in alphabetical order. Nothing inside
  them is touched.

| Quirk | Vendor | Method | Shape |
|---|---|---|---|
| [The output cap's name](#1-the-output-caps-name) | OpenAI, and every other vendor the other way | `NameOutputCap` | OpenAI |
| [Usage on every chunk](#2-usage-on-every-chunk-of-a-stream) | OpenAI refuses the option | `UsagePerChunk` | OpenAI |
| [A tool typed `custom`](#3-a-tool-typed-custom) | DeepSeek | `UntypeCustomTools` | Anthropic |
| [A `developer` message](#4-a-developer-message) | DeepSeek | `DeveloperAsSystem` | OpenAI |
| [A past tool call with no reasoning](#5-a-past-tool-call-with-no-reasoning) | DeepSeek | `BlankReasoningContent`, `BlankThinkingBlock` | both |
| [A forced tool while thinking](#6-a-forced-tool-while-thinking) | DeepSeek | `UnthinkForcedFunction`, `UnthinkForcedTool` | both |
| [An Anthropic front that reads a Bearer](#7-an-anthropic-front-that-reads-a-bearer) | Baseten | `Headers` | Anthropic |
| [A function tool while the model reasons](#8-a-function-tool-while-the-model-reasons) | OpenAI | `UnreasonWithTools` | OpenAI |
| [A temperature while the model reasons](#9-a-temperature-while-the-model-reasons) | OpenAI | `DefaultSampling` | OpenAI |
| [A dearer price class](#10-a-dearer-price-class) | every vendor | none: ours, in `vendorfields` | Anthropic |

Four of these change what the model does: 6, 8, 9 and 10. The caller is told of each on the
answer, in the `X-Grove-Changed` header. 6 and 8 are not applied when the caller said what they
wanted. 9 and 10 override what the caller said.

---

## 1. The output cap's name

**What the vendor does.** OpenAI answers 400 to `max_tokens` and reads only
`max_completion_tokens`. DeepSeek and Baseten read `max_tokens`; sent the newer name alone, the
output is not capped by it. Measured 2026-10-04 and 2026-10-05.

**The rewrite.** The cap goes under the one name the vendor reads. Sent under both, the newer
name's value is the caller's word. An engine of ours reads either and gets the body as sent.

The caller sends, to an OpenAI model:

```json
{"model": "openai/gpt-6-luna", "max_tokens": 64, "messages": [{"role": "user", "content": "hi"}]}
```

OpenAI gets:

```json
{"model": "gpt-6-luna", "max_completion_tokens": 64, "messages": [{"role": "user", "content": "hi"}]}
```

The caller sends, to a DeepSeek model:

```json
{"model": "deepseek/deepseek-v4-flash", "max_tokens": 64, "max_completion_tokens": 8, "messages": [{"role": "user", "content": "hi"}]}
```

DeepSeek gets:

```json
{"model": "deepseek-v4-flash", "max_tokens": 8, "messages": [{"role": "user", "content": "hi"}]}
```

---

## 2. Usage on every chunk of a stream

**What the vendor does.** A stream that is cut has no last chunk, and the last chunk is where
usage normally comes. `stream_options.continuous_usage_stats` asks for the running count on every
chunk. Our engines and Baseten take it. OpenAI answers 400 to it. DeepSeek ignores it. Measured
2026-10-05. Morph takes it on its DeepSeek models and Ergo, where the prompt count is whole from
the first chunk, and ignores it on its GLM models, under this name or any other tried. Its
reference does not name the option (2026-12-02).

**The rewrite.** `include_usage` is added to every stream. `continuous_usage_stats` is added only
where it is taken: our engines, Baseten and Morph.

The caller sends:

```json
{"model": "baseten/deepseek-v4.1-flash", "stream": true, "messages": [{"role": "user", "content": "hi"}]}
```

Baseten gets:

```json
{"model": "deepseek-ai/DeepSeek-V4.1-Flash", "stream": true, "stream_options": {"include_usage": true, "continuous_usage_stats": true}, "messages": [{"role": "user", "content": "hi"}]}
```

OpenAI and DeepSeek get `"stream_options": {"include_usage": true}`.

---

## 3. A tool typed `custom`

**What the vendor does.** DeepSeek's Anthropic front answers 422 to a tool that carries
`"type": "custom"`:

```
Failed to deserialize the JSON body into the target type: tools[0]: unknown variant `custom`,
expected `web_search_20250305` or `web_search_20260209`
```

Anthropic's API takes that type: it is the written-out name of a caller's own tool, and a tool with
no `type` means the same. litellm always writes it. Measured 2026-10-05.

**The rewrite.** `"type": "custom"` is removed from each tool. Any other type stays. A type the
route's `denied_tools` lists (a tool the vendor would run on its side) never gets here: `route`
refuses it with a 400 first.

The caller sends, on `/anthropic/v1/messages`:

```json
{
  "model": "deepseek/deepseek-v4-flash",
  "max_tokens": 256,
  "messages": [{"role": "user", "content": "What is the weather in Paris?"}],
  "tools": [
    {"type": "custom", "name": "get_weather", "description": "Get the weather for a city",
     "input_schema": {"type": "object", "properties": {"city": {"type": "string"}}}},
    {"type": "web_search_20250305", "name": "web_search", "max_uses": 1}
  ]
}
```

DeepSeek gets these tools:

```json
[
  {"description": "Get the weather for a city",
   "input_schema": {"type": "object", "properties": {"city": {"type": "string"}}}, "name": "get_weather"},
  {"max_uses": 1, "name": "web_search", "type": "web_search_20250305"}
]
```

---

## 4. A `developer` message

**What the vendor does.** DeepSeek answers 422 to a message whose role is `developer`:

```
Failed to deserialize the JSON body into the target type: messages[0].role: unknown variant
`developer`, expected one of `system`, `user`, `assistant`, `tool`, `latest_reminder`
```

OpenAI and Baseten follow such a message. Newer OpenAI SDKs write `developer` where older ones
wrote `system`. Measured 2026-10-05.

**The rewrite.** The role becomes `system`.

The caller sends:

```json
{
  "model": "deepseek/deepseek-v4-flash",
  "messages": [
    {"role": "developer", "content": "Answer in one word."},
    {"role": "user", "content": "What is the capital of France?"}
  ]
}
```

DeepSeek gets these messages:

```json
[
  {"content": "Answer in one word.", "role": "system"},
  {"content": "What is the capital of France?", "role": "user"}
]
```

---

## 5. A past tool call with no reasoning

**What the vendor does.** DeepSeek thinks by default, and returns its reasoning beside a tool
call. When that turn is sent back in the history without the reasoning, DeepSeek answers 400:

```
The `reasoning_content` in the thinking mode must be passed back to the API.
```

and on its Anthropic front:

```
The `content[].thinking` in the thinking mode must be passed back to the API.
```

Most clients do not send reasoning back, so the second turn of a tool conversation fails. A plain
past turn needs no reasoning. A tool-call turn with *empty* reasoning is taken, and DeepSeek goes on
thinking. Baseten asks for none. Measured 2026-10-05.

**The rewrite.** A past assistant turn that called a tool and has no reasoning gets an empty one.
A turn that has its reasoning is left alone. Nothing is added when the caller disabled `thinking`:
DeepSeek asks for no reasoning then.

On the OpenAI shape, the caller sends:

```json
{
  "model": "deepseek/deepseek-v4-flash",
  "messages": [
    {"role": "user", "content": "What is the weather in Paris?"},
    {"role": "assistant", "content": "",
     "tool_calls": [{"id": "call_1", "type": "function", "function": {"name": "get_weather", "arguments": "{\"city\": \"Paris\"}"}}]},
    {"role": "tool", "tool_call_id": "call_1", "content": "18C and sunny"}
  ]
}
```

DeepSeek gets the assistant turn as:

```json
{"content": "", "reasoning_content": "", "role": "assistant",
 "tool_calls": [{"id": "call_1", "type": "function", "function": {"name": "get_weather", "arguments": "{\"city\": \"Paris\"}"}}]}
```

On the Anthropic shape, the caller sends:

```json
{
  "model": "deepseek/deepseek-v4-flash",
  "max_tokens": 256,
  "messages": [
    {"role": "user", "content": "What is the weather in Paris?"},
    {"role": "assistant", "content": [{"type": "tool_use", "id": "toolu_1", "name": "get_weather", "input": {"city": "Paris"}}]},
    {"role": "user", "content": [{"type": "tool_result", "tool_use_id": "toolu_1", "content": "18C and sunny"}]}
  ]
}
```

DeepSeek gets the assistant turn as:

```json
{"content": [
   {"type": "thinking", "thinking": "", "signature": ""},
   {"type": "tool_use", "id": "toolu_1", "name": "get_weather", "input": {"city": "Paris"}}
 ], "role": "assistant"}
```

---

## 6. A forced tool while thinking

**What the vendor does.** DeepSeek refuses a forced tool while it thinks, and it thinks by
default:

```
Thinking mode does not support this tool_choice
```

On the OpenAI shape that is `tool_choice` `"required"` or one naming a function. On the Anthropic
shape it is `{"type": "tool", …}`; `{"type": "any"}` is taken. With thinking disabled each is
answered with the tool call. Baseten takes all of them. Measured 2026-10-05.

**The rewrite.** `thinking` is disabled for that request. This changes what the model does: the
tool is called, without reasoning first. So it is applied only when the caller said nothing about
thinking, and the answer says so:

```
X-Grove-Changed: thinking=disabled
```

A caller who sent `thinking` (or `reasoning_effort` on the OpenAI shape) and a forced tool asked
for both, and gets DeepSeek's refusal.

The caller sends:

```json
{
  "model": "deepseek/deepseek-v4-flash",
  "messages": [{"role": "user", "content": "What is the weather in Paris?"}],
  "tools": [{"type": "function", "function": {"name": "get_weather", "parameters": {"type": "object", "properties": {"city": {"type": "string"}}}}}],
  "tool_choice": "required"
}
```

DeepSeek gets the same body with one field more:

```json
{"thinking": {"type": "disabled"}}
```

On the Anthropic shape, the caller sends `"tool_choice": {"type": "tool", "name": "get_weather"}`
and DeepSeek gets the same field added.

Sent as is, and refused by DeepSeek:

```json
{"tool_choice": "required", "thinking": {"type": "enabled"}}
```

---

## 7. An Anthropic front that reads a Bearer

**What the vendor does.** Anthropic's API reads the key from the `x-api-key` header, and so does
DeepSeek's Anthropic front. Baseten's Anthropic front answers 401 to it:

```json
{"error": "please check the api-key you provided"}
```

It reads the key as `Authorization: Bearer`, the header its OpenAI front takes. The message reads
as if the caller's key were wrong; it is the vendor's key in a header it does not read. Measured
2026-10-05, at Baseten directly and through a gateway.

**The rewrite.** A header, not a field: the vendor's key goes out as a Bearer, and nothing else —
Baseten asks no version header; a Model Provider's Extra Headers row would add one.

The caller sends, on `/anthropic/v1/messages`:

```
x-api-key: <the caller's gateway key>
anthropic-version: 2023-06-01
```

Baseten gets:

```
Authorization: Bearer <Baseten's key>
```

DeepSeek gets `x-api-key: <the vendor's key>`; Anthropic the same plus `anthropic-version: 2023-06-01`,
the one header its own front requires, from its type.

---

## 8. A function tool while the model reasons

**What the vendor does.** OpenAI's luna and sol reason by default, and on chat completions they
refuse a function tool while they do:

```
Function tools with reasoning_effort are not supported for gpt-6-luna in /v1/chat/completions.
To use function tools, use /v1/responses or set reasoning_effort to 'none'.
```

So a plain tool request, with no word about reasoning, is a 400. With `reasoning_effort: "none"`
it is answered with the tool call. DeepSeek and Baseten take tools while thinking. Measured
2026-10-05.

**The rewrite.** `reasoning_effort: "none"` is added when the request has tools and the caller
sent no `reasoning_effort`. This changes what the model does: it answers without reasoning. The
answer says so:

```
X-Grove-Changed: reasoning_effort=none
```

A caller who set an effort and sent tools asked for both, and gets OpenAI's refusal. The way to
have both is OpenAI's Responses API, which the gateway does not serve.

The caller sends:

```json
{
  "model": "openai/gpt-6-luna",
  "messages": [{"role": "user", "content": "What is the weather in Paris?"}],
  "tools": [{"type": "function", "function": {"name": "get_weather", "parameters": {"type": "object", "properties": {"city": {"type": "string"}}}}}]
}
```

OpenAI gets the same body with one field more:

```json
{"reasoning_effort": "none"}
```

Sent as is, and refused by OpenAI:

```json
{"reasoning_effort": "high", "tools": [{"type": "function", "function": {"name": "get_weather"}}]}
```

It is applied to every OpenAI model, so each one routed must take `"none"`. Luna and sol do.

---

## 9. A temperature while the model reasons

**What the vendor does.** OpenAI's luna and sol reason by default, and while they do they take no
sampling of the caller's:

```
Unsupported value: 'temperature' does not support 0.7 with this model. Only the default (1) value is supported.
Unsupported parameter: 'top_p' is not supported with this model.
Unsupported parameter: 'logprobs' is not supported with this model.
```

A temperature of 0, 0.7 or 1.5 is a 400, and so is a `top_p` of 0.5, and `logprobs`. A temperature
or `top_p` of 1 is taken. With `reasoning_effort: "none"` every one of them is taken. Many clients
send a temperature on every request, so they cannot use these models at all. Measured 2026-10-06.

**The rewrite.** Unless reasoning is off, `temperature`, `top_p`, `logprobs` and `top_logprobs` are
dropped (a `temperature` or `top_p` of 1 is left). Unlike 6 and 8, this overrides something the
caller asked for: the other way to make the request work would be to switch the reasoning off, and
the reasoning is what these models are for. The answer names each field that was dropped:

```
X-Grove-Changed: temperature=default, top_p=default
```

Reasoning is off, and the caller's sampling goes as sent, when the caller sent
`reasoning_effort: "none"`, or when the request has tools and no effort (quirk 8 switched it off).

The caller sends:

```json
{"model": "openai/gpt-6-sol", "temperature": 0.2, "top_p": 0.9, "messages": [{"role": "user", "content": "hi"}]}
```

OpenAI gets:

```json
{"model": "gpt-6-sol", "messages": [{"role": "user", "content": "hi"}]}
```

Sent as is, and taken:

```json
{"model": "openai/gpt-6-sol", "temperature": 0.2, "reasoning_effort": "none", "messages": [{"role": "user", "content": "hi"}]}
```

It is applied to every OpenAI model, so each one routed must reason by default, as luna and sol do.
An OpenAI model that does not would have its temperature taken from it for nothing: it needs a
per-model switch before it is routed.

---

## Adding one

1. Measure it through a gateway: the vendor's status and words, and the request that is taken
   instead. A rewrite goes in only if that request means what the caller's did.
2. Add a row to README.md's "What each upstream was seen to do", with the date.
3. A rewrite one of the methods already names: override it on that vendor's type, in its file,
   and name it in the type's `Quirks`. A new one: add the method to `Vendor` in `vendor.go`, a
   no-op on `base`, a named slot in `chat` or `messages` there, and the override on the vendor,
   with a test in `vendorfields_test.go` (`TestEachUpstreamDeclaresTheQuirksItHas` wants the
   least body it acts on). A header: override `Headers`, as Baseten does. A rewrite that is ours
   rather than a vendor's refusal (fast mode, the cache partition's `CacheKey`, a field a vendor is
   not sent in its `DroppedFields`) is a method with no slot and no name: a row cannot switch it off. A new vendor: a file of its name with a type
   embedding `base`, and a row in `known`.
4. Add a section here: what the vendor does, the rewrite, what is sent and what the vendor gets.

## 10. A dearer price class

**What the vendor does.** Anthropic runs a request with `speed: "fast"` (and the
`fast-mode-2026-02-01` beta) on its faster tier, at twice the per-token rate, and one with
`inference_geo: "us"` in the United States only, at 1.1 times the rate on every token count
(2026-12-22, `claude-sonnet-5-5`: taken, and the answer's `usage.inference_geo` says `us`). Nothing
here prices either class, so a caller who sends one would be billed the standard rate for it.

**The rewrite.** `speed` and `inference_geo` are removed on the Anthropic shape for every vendor:
the request runs at the class the vendor account defaults to. Not a vendor's quirk but our own
refusal to pay for it, so no vendor type has a say: it is `vendorfields`' own. OpenAI's tier is
`service_tier`, which the `servicetier` transform drops on every hop. The answer says so, naming
each field dropped (`inference_geo=default` for the other):

```
X-Grove-Changed: speed=default
```

An account that has to run in the United States says so on its Model Provider, in an Extra Body
row (`inference_geo`, `"us"`): the row reaches here as the route's `body`, `providerbody` writes it
on every request, and neither drop above takes a field a row sets. Its models are priced at 1.1
times.

The caller sends, on `/anthropic/v1/messages`:

```json
{"model": "anthropic/claude-opus-5-5", "max_tokens": 64, "speed": "fast", "messages": [{"role": "user", "content": "hi"}]}
```

The vendor gets:

```json
{"max_tokens": 64, "messages": [{"role": "user", "content": "hi"}], "model": "claude-opus-5-5"}
```

## 11. A tool added mid-conversation

**What the vendor does.** Claude Code 2.1 adds a tool mid-conversation with a `role: system`
message in `messages`. The message holds `tool_addition` blocks (`{"type": "tool_addition",
"tool": {"type": "tool_definition", "definition": {"name": …, "description": …, "input_schema":
…}}}`), or a `tool_removal` naming a tool, next to its text. Anthropic accepts this. Morph answers
400 `system blocks must be of type 'text'` (2026-11-09), on every such message.

**The rewrite.** `fold_tool_changes`, on Morph: each definition is added to `tools`, a removal
takes its tool out of `tools`, and the message keeps its text and `cache_control` as sent. The
caller is not told: the model gets the same tools either way. Measured 2026-11-09: with the blocks
removed, Morph answers 200 whether the text stays a system message, moves into `system` or becomes
a user message. It stays.

`defer_loading` would keep the added tool out of the prompt, but Morph accepts the field and
ignores it: the model lists a deferred tool when asked which tools it has (2026-11-09), and Morph's
tool search tool is accepted and not run. So the tool is added outright, and Morph's prompt cache
misses on that one request, the one that adds the tool.

The caller sends, on `/anthropic/v1/messages`:

```json
{"model": "morph/deepseek-v4.1-flash-1017", "max_tokens": 64,
 "tools": [{"name": "read", "input_schema": {"type": "object"}}],
 "messages": [{"role": "user", "content": "hi"},
  {"role": "system", "content": [
    {"type": "text", "text": "a reminder", "cache_control": {"type": "ephemeral", "ttl": "1h"}},
    {"type": "tool_addition", "tool": {"type": "tool_definition", "definition": {"name": "grep", "input_schema": {"type": "object"}}}}]}]}
```

The vendor gets:

```json
{"model": "deepseek-v4.1-flash-1017", "max_tokens": 64,
 "tools": [{"name": "read", "input_schema": {"type": "object"}}, {"name": "grep", "input_schema": {"type": "object"}}],
 "messages": [{"role": "user", "content": "hi"},
  {"role": "system", "content": [
    {"type": "text", "text": "a reminder", "cache_control": {"type": "ephemeral", "ttl": "1h"}}]}]}
```

## 12. A run tag

**What the vendor does.** Morph schedules a tool-calling loop as one run when each of its requests
carries the same `run_id`: the run is pinned to the worker holding its cache, and a request with
`run_final: true` releases it without calling the model. `parent_run_id` names the run a subagent
came from. It reads the same three as `program_id`, `parent_program_id` and `program_final`. Its
reference reads them for Kimi K3.1 alone: `morph-glm53flash` and `morph-dsv41flash-1017` answered a
`run_final` call as any other request, tokens and all (2026-11-17).

**The rewrite.** All six are removed on a hop to Morph, on either shape. Morph does not say what a
run id is scoped by, and every team dials it with one key: two teams sending one id could be
scheduled as one run, and one's release could end the other's. Not a quirk a row switches off: the
reason is ours, so it is the type's `DroppedFields`, taken off by `vendorfields` ahead of the
quirks. A release call reaches Morph as an ordinary request and is answered and billed as one, as
it already was on these two models. The answer says so:

```
X-Grove-Changed: run_id=none
```

The caller sends, on `/openai/v1/chat/completions`:

```json
{"model": "morph/glm-5.3-flash", "max_tokens": 64, "run_id": "run-8f2c1a", "messages": [{"role": "user", "content": "hi"}]}
```

The vendor gets:

```json
{"max_tokens": 64, "messages": [{"role": "user", "content": "hi"}], "model": "morph-glm53flash"}
```

## 13. A first usage count that is an estimate

**What the vendor does.** An Anthropic stream reports usage twice: `message_start` carries the
prompt count and its cache buckets, `message_delta` the output. Morph's `message_start` carries an
estimate off the prompt's length, with no cache bucket, and its `message_delta` the count. One
prompt of about 39,000 characters (2026-12-02) answered:

```json
{"type": "message_start", "message": {"usage": {"input_tokens": 9813, "output_tokens": 0}}}
{"type": "message_delta", "usage": {"input_tokens": 79, "output_tokens": 64, "cache_read_input_tokens": 2752, "cache_creation_input_tokens": 0}}
```

Its plain answer and its chat shape count the same prompt as 2831. The estimate also reads low:
4698 for a prompt of 8899. DeepSeek's and Baseten's Anthropic fronts carry the count on both
events.

**The reading.** Nothing is rewritten: the stream reaches the caller as Morph sent it. No vendor
type names this: metering reads every upstream's stream the same way (`domain.ParseSplitUsage`).
The last usage line is the running total, so each prompt counter it carries replaces the first
line's: a prompt of 2831 with 2752 cached, where the larger of the two counts was 9813. A stream
that ended before its last usage line, a client that left, has the estimate alone and is counted
by it.

**A stream the client left.** It is counted by the usage that arrived and by nothing else, and
what arrives depends on the shape and the model. Morph bills a stream it reported no usage on by
an estimate of its own: about one token per 3 characters of the prompt. A prompt of 39,000
characters, about 2,850 tokens when its stream finishes, left after 40 frames (2026-12-02):

| | The gateway counts | Morph bills |
|---|---|---|
| OpenAI shape, Ergo | 2,850 input, 2,816 of it a cache read, and 46 to 49 output: the running count of [section 2](#2-usage-on-every-chunk-of-a-stream) | the same input and cache read, and the output within 10 tokens |
| OpenAI shape, DeepSeek V4.1 Flash | 2,861 input and 128 to 322 output: the running count | the same input; 880 output over three streams where 593 had arrived |
| OpenAI shape, GLM 5.3 Flash | nothing: it sends no running count | 13,107 input, the estimate |
| Anthropic shape | 9,823 input, the `message_start` estimate, and no output | 13,109 input, the estimate |

Three streams on each of the first two rows, one on each of the others. Asked with
`include_usage` alone, the same Ergo streams are billed 13,107 input each. Not handled: what
Morph bills beyond the usage that arrived, on its GLM models and on the Anthropic shape, and the
output it made after the last chunk that reached the gateway.

What Morph bills is its account usage, `GET https://api.morphllm.com/api/v1/account/usage`, by
day and model, read before and after. A request that finishes is billed there as the gateway
counts it, to the token (22 requests, both shapes, plain and streamed, the same day).

## 14. An answer format that carries no usage

**What the vendor does.** Morph answers a transcription in the format the form's `response_format`
asks for. `json` carries `usage` (`{"type": "duration", "seconds": 33.623}`), `verbose_json` a
top-level `duration`, and a stream ends on `transcript.text.done` with its usage in tokens. `text`,
`srt` and `vtt` are the words or the subtitle file and nothing else: no usage in the body, none in a
header. Morph bills the audio all the same: one upload of each raised its own usage report by 421
input tokens, what the same 33.6 s clip costs as `json` (2026-12-21).

**What the gateway does.** Not a rewrite: an upload asking Morph for `srt` or `vtt` is refused, the
client's **400**, since the answer would leave nothing to charge on. Not a quirk a row switches off:
the reason is ours, so it is the type's `RefusedFormats`, read where a vendor route's form is
re-encoded for its `model`, wherever in the form the field sits. Nothing is held against Morph or
its key.

The caller sends, on `/openai/v1/audio/transcriptions`:

```
model=morph/transcribe  response_format=srt  file=@clip.wav
```

The caller gets:

```json
{"error": {"message": "response_format srt is not supported for this model: ask for json, verbose_json or text", "type": "invalid_request_error"}}
```

**For now.** `text` is still sent and is charged nothing. Two ways to serve all three and charge
for them, neither built: ask Morph for JSON and answer in the format the caller asked for (`text` is
the `text` field as it is, byte for byte on one clip; a subtitle file is built from
`verbose_json`'s segments), or measure the clip's length off the upload.

## 15. A summary billed apart

**What the vendor does.** Anthropic compacts a conversation on its own side when asked: at a token
threshold, by a `compact_20260112` edit under `context_management` (beta `compact-2026-01-12`), or
on demand, by a top-level `compaction` (beta `compact-2026-09-04`). The summary is a model call of
its own, billed at the model's rates and reported in `usage.iterations` alone. The top-level counts,
which an answer is metered off, leave it out: on one streamed request to Claude Sonnet 5.5 the top
level read 675 input and 386 output tokens beside a `compaction` iteration of 52,858 and 608
(2026-12-22), a charge of about $0.005 against a bill of about $0.117. On demand the top level is
zero, by Anthropic's reference; not measured here.

**What the gateway does.** Not a rewrite: a request asking Anthropic for either is refused, the
client's **400**, before the dial and with nothing metered. Not a quirk a row switches off: the
reason is ours, so it is the type's `Refuses`, asked by the `transform` middleware before the
rewrites. Any edit named `compact_…` is refused, so a later version is not sent unmeasured. An edit
that only clears context (`clear_tool_uses_…`, `clear_thinking_…`) is no model call and goes
through, and so does a `compaction` block the caller sends back in `messages`.

The caller sends, on `/anthropic/v1/messages`:

```json
{"model": "anthropic/claude-sonnet-5-5", "max_tokens": 1024, "messages": [...],
 "context_management": {"edits": [{"type": "compact_20260112"}]}}
```

The caller gets:

```json
{"error": {"message": "anthropic/claude-sonnet-5-5 does not run compact_20260112", "type": "invalid_request_error"}, "type": "error"}
```

**For now.** A caller summarizes on its own side. Claude Code 2.1.355 asks for neither: its
`context_management` holds a `clear_thinking_20251015` edit alone (2026-12-22). To serve a
compaction: meter the sum of `usage.iterations` when an answer carries one, each entry at the
model's own rates.
