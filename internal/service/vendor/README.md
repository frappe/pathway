# service/vendor: one type per upstream

## Purpose

This package holds what pathway knows about each upstream that the API shape does not say. It has one type for each vendor and one type for the engines. A type defines the request rewrites, the credential headers, the cache partition field and the meaning of the answers and the refusals of its upstream. pathway does not convert between the OpenAI shape and the Anthropic shape.

Main sections:

- [The client interface](#the-client-interface)
- [Vendor types](#vendor-types)
- [Layout](#layout)
- [Configuration](#configuration)
- [Operation](#operation)
- [What each upstream was seen to do](#what-each-upstream-was-seen-to-do)

## The client interface

Clients use one of two shapes: OpenAI and Anthropic. Nothing converts between the shapes. pathway reaches a vendor only on the paths of the `dialect` of its route row:

| `dialect` | Paths |
|---|---|
| `openai` | `/openai/v1/chat/completions` and `/openai/v1/embeddings` |
| `anthropic` | `/anthropic/v1/messages` |

The rewrites of a vendor type run on `/v1/chat/completions` and `/v1/messages` only.

An engine accepts both shapes and its own extra fields. pathway changes only these fields on a hop to an engine:

- `model`, when the route row has an `upstream_model`
- `stream_options` on a stream: `include_usage` and `continuous_usage_stats` are set to `true`
- `service_tier`: dropped
- `cache_salt`, when `isolate_caches` is on: the tenant
- `fallbacks`: removed

The remainder of this section is about a hop to a vendor.

### Known fields

pathway has no list of request fields in code, and it checks no field against a list. This table is a reference list of the fields of each shape:

| Shape | Fields |
|---|---|
| OpenAI chat | `model`, `messages`, `max_completion_tokens` (older name `max_tokens`), `temperature`, `top_p`, `n`, `stop`, `stream`, `stream_options`, `presence_penalty`, `frequency_penalty`, `logit_bias`, `logprobs`, `top_logprobs`, `seed`, `user`, `tools`, `tool_choice`, `parallel_tool_calls`, `response_format`, `reasoning_effort`, `metadata`, `store`, `service_tier`, `modalities`, `audio`, `prediction`, `prompt_cache_key`, `safety_identifier`, `verbosity`, `web_search_options` |
| Anthropic messages | `model`, `messages`, `max_tokens`, `system`, `metadata`, `stop_sequences`, `stream`, `temperature`, `top_p`, `top_k`, `tools`, `tool_choice`, `thinking`, `service_tier`, `output_config`, `container`, `mcp_servers`, `context_management` |
| Both shapes, pathway's own field | `fallbacks`. pathway reads it and never forwards it. |

### Fields that pathway changes for a vendor

The table shows what a vendor gets in place of what the client sent.

| Field | Shape | Vendor | What the vendor gets | Transform |
|---|---|---|---|---|
| `model` | Both | Every vendor | Its own id for the model. | `modelmap` |
| `max_completion_tokens` / `max_tokens` | OpenAI | Every vendor | The name that the vendor reads. See [Output cap](#output-cap). | `vendorfields` |
| `stream_options` | OpenAI | Every vendor | `include_usage: true` on a stream. See [Stream options](#stream-options). | `streamusage` |
| The `type` of a tool | Anthropic | DeepSeek | The tool without `"type": "custom"`. See [Custom tool type](#custom-tool-type). | `vendorfields` |
| `speed` | Anthropic | Every vendor | Removed. See [Speed](#speed). | `vendorfields` |
| A `role: system` message in `messages` that has `tool_addition` or `tool_removal` blocks | Anthropic | Morph | The message with its other blocks only. The changes go into `tools`. See [Deferred tools at Morph](#deferred-tools-at-morph). | `vendorfields` |
| A `developer` message | OpenAI | DeepSeek | A `system` message. DeepSeek knows no `developer` role. | `vendorfields` |
| A past tool-call turn that came back without its reasoning | Both | DeepSeek | An empty reasoning is added. See [Past tool-call turn without reasoning](#past-tool-call-turn-without-reasoning). | `vendorfields` |
| `thinking`, when a tool is forced | Both | DeepSeek | `{"type": "disabled"}` is added. See [Thinking with a forced tool](#thinking-with-a-forced-tool). | `vendorfields` |
| `reasoning_effort`, when the request has tools | OpenAI | OpenAI | `"none"` is added. See [Reasoning effort with tools](#reasoning-effort-with-tools). | `vendorfields` |
| `temperature`, `top_p`, `logprobs`, `top_logprobs` | OpenAI | OpenAI | Dropped while the model reasons. See [Sampling fields](#sampling-fields). | `vendorfields` |
| `service_tier` | Both | Every vendor | Dropped. See [Service tier](#service-tier). | `servicetier` |
| `prompt_cache_key` | OpenAI | OpenAI | The tenant, when `isolate_caches` is on. See [Cache partition fields](#cache-partition-fields). | `cachekey`, from the type's `CacheKey` |
| `user_id` (OpenAI shape), `metadata.user_id` (Anthropic shape) | Both | DeepSeek | The tenant, when `isolate_caches` is on. See [Cache partition fields](#cache-partition-fields). | `cachekey`, from the type's `CacheKey` and `MetadataCacheKey` |
| `cache_salt` | Both | Every vendor | Removed, when `isolate_caches` is on. A vendor has no such field. | `cachesalt` |
| `run_id`, `parent_run_id`, `run_final`, and the same three as `program_id`, `parent_program_id`, `program_final` | Both | Morph | Removed. See [Run tags](#run-tags). | `vendorfields`, from the type's `DroppedFields` |
| `fallbacks` | Both | Every vendor | Removed. It is pathway's own field. | The `body` stage |
| Every other field, in the reference list or not | Both | Every vendor | As the client sent it. | None |

#### Output cap

OpenAI gets `max_completion_tokens`. Every other vendor gets `max_tokens`. If the client sent the cap under both names, the vendor gets the value of the newer name.

#### Stream options

When `stream` is `true`, `streamusage` sets `include_usage: true` in `stream_options`. It keeps the other options that the caller sent. It runs on `/v1/chat/completions` and `/v1/completions`.

It also sets `continuous_usage_stats: true` for Baseten, for Morph and for an engine (`UsagePerChunk`). It does not set it for OpenAI, which answers 400 to it, or for DeepSeek, which ignores it. A route row that lists `usage_per_chunk` in `skip_quirks` does not get it.

#### Custom tool type

DeepSeek refuses `"type": "custom"`, so pathway removes it for DeepSeek. A tool with no type means the same. Any other type stays.

#### Speed

pathway removes `speed` for every vendor. Fast mode costs twice the rate, and nothing in pathway prices it. pathway tells the caller with `X-Grove-Changed: speed=default`.

#### Past tool-call turn without reasoning

For DeepSeek, pathway adds an empty reasoning to the turn:

- On the OpenAI shape, a past message that has `tool_calls` and no `reasoning_content` gets `reasoning_content: ""`.
- On the Anthropic shape, a past message that has a `tool_use` block and no `thinking` block gets an empty thinking block in front.
- It adds nothing when the caller sent `thinking` with the type `disabled`.
- On the OpenAI shape, it adds nothing when pathway switched thinking off for a forced tool. That rewrite runs first.

#### Thinking with a forced tool

For DeepSeek, pathway adds `{"type": "disabled"}` as `thinking` when the two conditions for the shape are true:

| Shape | `tool_choice` | The caller sent |
|---|---|---|
| OpenAI | `"required"`, or an object of type `function` | No `thinking` and no `reasoning_effort`. |
| Anthropic | An object of type `tool`. `any` is not forced. | No `thinking`. |

pathway tells the caller with `X-Grove-Changed: thinking=disabled`.

#### Reasoning effort with tools

For OpenAI, pathway adds `"none"` as `reasoning_effort` when the request has at least one tool and the caller sent no `reasoning_effort`. pathway tells the caller with `X-Grove-Changed: reasoning_effort=none`.

#### Sampling fields

For OpenAI, pathway drops `temperature`, `top_p`, `logprobs` and `top_logprobs` unless `reasoning_effort` is `"none"`.

- A `temperature` or a `top_p` of 1 stays.
- A request with tools and no `reasoning_effort` keeps the fields, because the rewrite before this one sets `"none"`. See [Reasoning effort with tools](#reasoning-effort-with-tools).
- pathway tells the caller of each field that it dropped, for example `X-Grove-Changed: temperature=default, top_p=default`.

#### Service tier

pathway drops `service_tier` on every JSON path and for every upstream, also for an engine. The field selects the price class of the vendor, and nothing in pathway prices that class. pathway tells the caller with `X-Grove-Changed: service_tier=default`.

#### Cache partition fields

`cachekey` runs only when `isolate_caches` is on. It sets the field to the tenant, which is the Grove Team of the key. If the caller sent a string value, the vendor gets `<team>:<value>`. It changes nothing when the key has no team, or when the value that the caller sent is not a string.

- OpenAI, `prompt_cache_key`: the cache accounting of a key belongs to the team, and no team can get into the cache of a different team.
- DeepSeek, `user_id` and `metadata.user_id`: the KV cache isolation of DeepSeek is per team.

#### Run tags

The scheduler of Morph reads these fields. Every team dials Morph with one key, so the run id of one team could be the run id of a different team. Thus pathway removes the fields for Morph. pathway tells the caller of each field that it removed, for example `X-Grove-Changed: run_id=none`.

### Rules for fields

- pathway forwards a field that is not in the reference list. It does not drop the field and does not refuse it. The list is not a gate. Thus a new field of a vendor works on the day that the vendor releases it. The vendor refuses what it does not accept.
- The one gate is the `denied_tools` of the route row. A request that names a denied tool type or a denied top-level field gets 400 before the dial. See [`denied_tools`](../../repository/redis/README.md#denied_tools).
- pathway sends a listed field even when a vendor cannot accept it, because a drop would change what the caller asked for. The refusal of the vendor goes to the client. If the model that refused is itself a fallback model, the request moves to the next fallback model (see [Fallback models](../routing/README.md#fallback-models)).

### Rewrites that change what the model does

pathway tells the caller of each rewrite that changes what the model does. It uses the response header `X-Grove-Changed`, which lists the changes of the attempt that answered as `field=value`, with commas between them. Three such rewrites belong to a vendor:

1. A forced tool switches the thinking of DeepSeek off.
2. Tools switch the reasoning of OpenAI off (`reasoning_effort: "none"`).
3. While an OpenAI model reasons, pathway drops its `temperature`, `top_p`, `logprobs` and `top_logprobs`. OpenAI accepts none of them at that time. This rewrite overrides what the caller asked for.

`X-Grove-Changed` also names these changes, which pathway makes for every vendor or from a field list:

- `speed=default`. See [Speed](#speed).
- `service_tier=default`. See [Service tier](#service-tier).
- `<field>=none` for each field in the `DroppedFields` of the vendor type. See [Run tags](#run-tags).

Rewrites 1 and 2 exist because each vendor refuses the two together. They apply only when the caller said nothing about thinking or effort. A caller who asked for both gets the refusal of the vendor.

### Responses

- Only a few named response headers of an upstream reach the client (see [Headers](../../transport/http/README.md#headers)).
- pathway does not convert responses. The shape that comes in is the shape that goes out. No vendor type changes the body (`Relay`).
- pathway writes the id that the client knows into every `"model"` field of the answer, whatever the vendor wrote there. It does this only when the `upstream_model` of the route row is a different id. The reason is that a model that is asked by an alias answers under the name behind the alias.
- The one exception is a refusal of pathway's own credential that the key ring cannot move off. The classes are `credential` and `quota`. Examples are a 401, a 402, and a 403 that names no model and no region. An account that the vendor reports as exhausted under a different 4xx is also a `quota`. That answer is the gateway's own 502 `upstream unavailable`. See [Retry after a key failure](../../repository/redis/README.md#retry-after-a-key-failure).

## Vendor types

Each upstream has one type in `internal/service/vendor/`. The type holds the differences of that upstream.

- The type is in a file with the name of the upstream. See [Layout](#layout).
- The type of a vendor is registered in `known` under the name that Grove pushes. pathway refuses a push that names a vendor that is not in `known` with 400.
- The `Vendor` interface in `vendor.go` is everything in which an upstream can differ.
- `base` is each method as the shape says. The type of a vendor overrides only what the vendor does differently.
- `known` holds five vendors: `anthropic`, `baseten`, `deepseek`, `morph` and `openai`.
- A route row that is not a vendor row gets the `engine` type (`vendor.Of`).

### Methods of the Vendor interface

There is one method per rewrite. The other methods are for the credential, the answer and the cache partition.

| Method | What it controls | Upstream that differs |
|---|---|---|
| `NameOutputCap` | The name under which the output cap is sent. | OpenAI reads `max_completion_tokens`. An engine gets the cap as sent. |
| `UsagePerChunk` | Whether pathway asks a stream for usage on every chunk. | True for an engine, Baseten and Morph. |
| `UntypeCustomTools` | A tool typed `"custom"`. | DeepSeek refuses it. |
| `DeveloperAsSystem` | A `developer` message. | DeepSeek refuses it. |
| `FoldToolChanges` | Tool changes in a `role: system` message. See [Deferred tools at Morph](#deferred-tools-at-morph). | Morph |
| `BlankReasoningContent`, `BlankThinkingBlock` | A past tool call with no reasoning. | DeepSeek refuses it. |
| `UnthinkForcedFunction`, `UnthinkForcedTool` | A forced tool while the model thinks. | DeepSeek refuses it. |
| `UnreasonWithTools` | A function tool while the model reasons. | OpenAI |
| `DefaultSampling` | The sampling fields of the caller while the model reasons. | OpenAI |
| `Headers` | The headers of the credential. | The Anthropic front of Baseten reads a Bearer, which `upstreamauth` sets. Anthropic also gets `anthropic-version`. |
| `Answered` | What the headers of the answer say about the hop. | Baseten: its own request id and its retries. An engine: nothing is read. |
| `Peeks`, `Classify` | Which refusals pathway reads to the end before it classes them, and what they mean. | A vendor: every 4xx. An engine: none, so its refusal is classed on the status only. |
| `Relay` | A rewrite of the answer itself. | No vendor needs it at this time. |
| `DroppedFields` | A field that the vendor reads and that pathway does not send. | Morph: its run tags. |
| `CacheKey`, `MetadataCacheKey` | Where the upstream partitions its prompt cache. | `cache_salt` for an engine, `prompt_cache_key` for OpenAI, `user_id` for DeepSeek. |
| `Quirks` | The names of the quirks that the type has. See [skip_quirks](#skip_quirks). | See [Quirks of each type](#quirks-of-each-type). |

[vendor_quirks.md](vendor_quirks.md) shows each rewrite, with what the caller sent and what the vendor gets.

### Quirks of each type

A quirk is a rewrite that a route row can switch off by name. `vendor.QuirkNames()` gives the 11 names.

| Type | Quirks |
|---|---|
| `base` (a vendor that is not in `known`), `anthropic` | `name_output_cap` |
| `openai` | `name_output_cap`, `unreason_with_tools`, `default_sampling` |
| `deepseek` | `name_output_cap`, `untype_custom_tools`, `developer_as_system`, `blank_reasoning_content`, `blank_thinking_block`, `unthink_forced_function`, `unthink_forced_tool` |
| `baseten` | `name_output_cap`, `usage_per_chunk` |
| `morph` | `name_output_cap`, `fold_tool_changes`, `usage_per_chunk` |
| `engine` | `usage_per_chunk` |

The rewrites of one shape run in a fixed order:

- OpenAI chat: `name_output_cap`, `developer_as_system`, `unthink_forced_function`, `blank_reasoning_content`, `unreason_with_tools`, `default_sampling`.
- Anthropic messages: `fold_tool_changes`, `untype_custom_tools`, `unthink_forced_tool`, `blank_thinking_block`.

The `DroppedFields` of the type come off the body before the first rewrite.

### Answer headers that a type reads

`Answered` reads these headers for the access line. An engine answers none of them.

| What | Header |
|---|---|
| The request id of the vendor | `X-Request-Id`, else `Request-Id`. For Baseten, else `X-Baseten-Request-Id`. |
| The time of the hop as the vendor measured it | `Openai-Processing-Ms` |
| The attempts on the side of the vendor | `X-Baseten-Model-Prediction-Attempts`, Baseten only |
| The back-off, on a status of 400 or more | `Retry-After` |
| The headroom, on a status of 400 or more | `X-Ratelimit-Remaining-Requests` and `X-Ratelimit-Remaining-Tokens`, else `Anthropic-Ratelimit-Requests-Remaining` and `Anthropic-Ratelimit-Tokens-Remaining` |

### Rewrites for each attempt

The `transform` stage runs below `retry` and `fallback`. Thus every transform, `vendorfields` and `streamusage` included, runs for each attempt on the body that the client sent. When a request moves to a different vendor, pathway writes the body again for that vendor.

## Layout

| File | What it owns |
|---|---|
| `vendor.go` | The `Vendor` interface, the quirk names and their order, and `known`. |
| `base.go` | `base`: each method as the shape says. |
| `body.go` | The helpers that read and write a body, which the types share. |
| `openai.go`, `deepseek.go`, `baseten.go`, `anthropic.go`, `morph.go` | The type of each vendor, in the file of its name. |
| `engine.go` | The type for the engines that Grove runs. |
| `vendor_test.go` | The tests of the package. |
| [vendor_quirks.md](vendor_quirks.md) | Each rewrite, with what the caller sent and what the vendor gets. |

## Configuration

### skip_quirks

A model of a vendor can be without one of the quirks of the vendor. The route row names such a model. Grove does not send `skip_quirks` at this time.

- `skip_quirks` on the route row lists the rewrite by the name of its method in snake case. pathway does not apply that rewrite to that model.
- Each type names the quirks that it has (`Quirks`). These are the quirks that a row can switch off for the models of the vendor.
- `vendor.QuirkNames()` is every name. pathway refuses a push that names any other quirk with 400.
- `streamusage` reads the name `usage_per_chunk`. `vendorfields` reads the other names.
- A row cannot switch off `DroppedFields`, the drop of `speed`, the drop of `service_tier` or the cache partition.

### isolate_caches

`isolate_caches` is a key of the tunables file. It is off by default. When it is on, pathway adds the transforms `cachesalt` and `cachekey` to the chain:

- `cachesalt` sets the `cache_salt` of an engine to the tenant, and removes `cache_salt` from a hop to a vendor.
- `cachekey` sets the cache partition field of a vendor type to the tenant.

The type names the field with `CacheKey` and `MetadataCacheKey`. Anthropic, Baseten and Morph name no field, so `cachekey` changes nothing for them. The partition is pathway's own rule and not a quirk. Thus no route row switches it off.

## Operation

### Add a vendor difference

Do this procedure when the `attempt` line of the access log, or a probe, shows that a vendor differs.

1. If a method already names the rewrite, override the method on the type of the vendor. Add its name to the `Quirks` of the type.
2. If no method names it, add the method to `Chat` or `Messages` in `vendor.go` and a no-op on `base`. Add an entry to the `chat` or `messages` list, with the name in snake case. Then do step 1.
3. Add the smallest body that the rewrite changes to `TestEachUpstreamDeclaresTheQuirksItHas`.
4. Add a row to the table in [What each upstream was seen to do](#what-each-upstream-was-seen-to-do), with the date of the measurement.

For the full procedure, see [Adding one](vendor_quirks.md#adding-one) in vendor_quirks.md.

### Add a vendor

1. Add a file with the name of the vendor. In it, add a type that embeds `base`.
2. Add the type to `known` in `vendor.go`, under the name that Grove pushes.
3. Add the name to the `provider_name` options of the Model Provider doctype in Grove.

A gateway that does not have the type refuses a push that names the vendor with 400.

## What each upstream was seen to do

This section lists what each upstream was seen to do through a gateway, and where the gateway acts on it. It is the only list of these observations. When a new difference shows up, add a row or a column, with the date of the measurement.

| Behavior | Engine (vLLM) | OpenAI | DeepSeek | Baseten | Morph | Handled by |
|---|---|---|---|---|---|---|
| Output cap field (OpenAI shape) | Either name. | `max_completion_tokens` only. 400 on `max_tokens`. | `max_tokens` (2026-10-04: capped at 16) | `max_tokens` (2026-10-05: capped at 16) | Not checked. | `vendorfields`, from `vendor` |
| `stream_options.continuous_usage_stats` | Accepted. | 400 (2026-10-05) | Ignored (2026-10-05) | Accepted (2026-10-05) | Accepted by its DeepSeek models and Ergo. Ignored by its GLM models. Its reference does not name it (2026-12-02). | `streamusage`, from `vendor`. Sent to the engines, Baseten and Morph. |
| Usage on every chunk of a stream | Yes, when asked. | No, the last chunk only. | No, the last chunk only. | Yes, asked or not. | Yes, when asked, on its DeepSeek models and Ergo. The last chunk only on its GLM models (2026-12-02). | `streamusage` asks an engine, Baseten and Morph. It does not ask OpenAI or DeepSeek. |
| A stream that is cut is metered | Yes, by the last whole chunk. | No. OpenAI also bills nothing for it (2026-09-30). | No. | Yes, by the last chunk received (2026-10-05: 44 + 33 tokens billed). | It depends on the shape and the model. See [Cut streams](#cut-streams). | The usage tee. What Morph bills beyond the usage that arrived is not handled. |
| `model` in the answer | The id it was started under. | The id it was asked by. | Can differ: `deepseek-v4-flash` answers as `deepseek-flash` (2026-10-04). | Not checked. | Not checked. | The response swap writes the id of the client, whatever came back. It runs when the `upstream_model` of the row is not that id. |
| Anthropic shape | Yes. | No. | Yes, its own front. | Yes. It reads the key as a Bearer, and answers 401 `please check the api-key you provided` to `x-api-key` (2026-10-05). | Yes, both shapes. `x-api-key` or a Bearer (2026-11-05). | The `dialect` of the route. `upstreamauth` sends Baseten a Bearer, from `vendor`. |
| A tool typed `"custom"` (Anthropic shape). The API reference of Anthropic accepts it, and litellm always sends it. | Not checked. | No such shape. | 422 ``unknown variant `custom`, expected `web_search_20250305` or `web_search_20260209` ``. The same tool with no type is a 200 with a `tool_use` (2026-10-05). | Accepted (2026-10-05). | Not checked. | `vendorfields`, from `vendor`. DeepSeek gets the tool without the type. |
| A server tool other than web search (Anthropic shape) | Not checked. | No such shape. | 422 `unknown variant` for bash, text editor, web fetch and code execution (2026-10-05). | Accepted and not run: the answer is prose (2026-10-05). | Not run (2026-11-05). | The `denied_tools` of the route, at `route`. A tool that Grove lists for the vendor is a 400 before the dial. The vendor refuses the others. |
| A forced tool: `tool_choice` `"required"` or a named function, `tool` on the Anthropic shape | Not checked. | Not checked. | 400 `Thinking mode does not support this tool_choice` while thinking is on, which is its default. Accepted with `thinking` disabled. `any` on the Anthropic shape is accepted (2026-10-05). | Accepted on both shapes (2026-10-05). | Not checked. | `vendorfields`, from `vendor`. DeepSeek gets `thinking` disabled, unless the caller said something about thinking. |
| A past tool-call turn sent back without its reasoning | Not checked. | Not checked. | 400 ``The `reasoning_content` in the thinking mode must be passed back to the API``, and ``The `content[].thinking` …`` on the Anthropic shape. Accepted with the reasoning, with it empty, or with `thinking` disabled (2026-10-05). | Accepted on both shapes. A thinking block with no `signature` is a 400 (2026-10-05). | Not checked. | `vendorfields`, from `vendor`. DeepSeek gets an empty one. |
| A function tool while the model reasons (chat) | Not checked. | 400 `Function tools with reasoning_effort are not supported … use /v1/responses or set reasoning_effort to 'none'` on luna and sol. Accepted with `reasoning_effort: "none"` (2026-10-05). | Accepted (2026-10-05). | Accepted (2026-10-05). | Not checked. | `vendorfields`, from `vendor`. OpenAI gets `reasoning_effort: "none"` when the caller set none. |
| A `temperature` or `top_p` other than 1, or `logprobs` (chat) | Not checked. | 400 while the model reasons, which is its default. See [Sampling fields at OpenAI](#sampling-fields-at-openai). | Not checked. | Not checked. | Not checked. | `vendorfields`, from `vendor`. OpenAI gets none of them unless `reasoning_effort` is `"none"`. A value of 1 stays. |
| `speed: "fast"` (Anthropic shape) | Not checked. | No such shape. | Not checked. | Not checked. | Not checked. | `vendorfields`. Dropped for every vendor, and the caller is told `speed=default`. This is pathway's own refusal to pay, not a quirk. |
| A `developer` message | Not checked. | Followed (2026-10-05). | 422 ``unknown variant `developer`, expected one of `system`, `user`, `assistant`, `tool`, `latest_reminder` `` (2026-10-05). | Followed (2026-10-05). | Not checked. | `vendorfields`, from `vendor`. DeepSeek gets it as `system`. |
| A past tool call with no `type` | Not checked. | 400 `Missing required parameter` (2026-10-05). | 422 ``missing field `type` `` (2026-10-05). | Accepted (2026-10-05). | Not checked. | Not handled. The vendor refuses. |
| Fields that only OpenAI reads: `prediction`, `prompt_cache_key`, `prompt_cache_retention`, `verbosity`, `store`, `web_search_options` | Not checked. | Its own. | All six ignored (2026-10-05). | 400 `Extra inputs are not permitted` on `prediction` and `web_search_options`. The other four are ignored (2026-10-05). | Not checked. | See [Fields that only OpenAI reads](#fields-that-only-openai-reads). |
| The account behind the key of the gateway is out of credit | Not applicable. | 429 `insufficient_quota` | 402 `Insufficient Balance` | Not checked. | Not checked. | `retry`, from the `Classify` of the vendor type (`domain.FailureClass`). See [Vendor account out of credit](#vendor-account-out-of-credit). |
| A remote image URL | Not checked. | Not checked. | DeepSeek downloads the image itself. See [Remote image URLs](#remote-image-urls). | The Pexels photo is accepted. The Wikimedia PNG is a 500. Base64 is accepted (2026-10-05). | Not checked. | Not handled. The gateway downloads nothing. |
| A `role: system` message inside `messages` with `tool_addition` / `tool_removal` blocks next to its text (Anthropic shape). Claude Code 2.1 adds a tool mid-conversation in this way. | Not checked. | No such shape. | Not checked. | Not checked. | 400 `system blocks must be of type 'text'` (2026-11-09). 200 after the blocks are removed and the text stays. | `vendorfields`, from `vendor`. Morph's `fold_tool_changes` adds each definition to `tools`, takes each removed tool out, and keeps the text of the message. |
| `defer_loading` on a tool, and the `tool_search_tool_regex_20251119` server tool (Anthropic shape) | Not checked. | No such shape. | Not checked. | Not checked. | Accepted and ignored. See [Deferred tools at Morph](#deferred-tools-at-morph). | Not handled. See [Deferred tools at Morph](#deferred-tools-at-morph). |
| Where a cache read is counted in an Anthropic-shape usage | Not checked. | No such shape. | Beside `input_tokens`. See [Cache read counts](#cache-read-counts). | Beside `input_tokens`. See [Cache read counts](#cache-read-counts). | Beside `input_tokens`, as Anthropic counts it. See [Cache read counts](#cache-read-counts). | Metering, for every upstream. See [Cache read counts](#cache-read-counts). |
| A run tag on the request: `run_id`, `parent_run_id`, `run_final`, or the same three as `program_id`, `parent_program_id`, `program_final` | Not checked. | Not checked. | Not checked. | Not checked. | Read by its scheduler. See [Run tags at Morph](#run-tags-at-morph). | `vendorfields`, from `vendor`. Morph's `DroppedFields` removes all six, and the caller is told. |

### Cut streams

Morph meters a cut stream differently for each shape and model:

- OpenAI shape, on its DeepSeek models and Ergo: the stream is metered by the last chunk received, and Morph bills the same prompt. Measured 2026-12-02: 2,850 input and 46 to 49 output counted on Ergo, and billed.
- Its GLM models send no running count.
- The Anthropic shape sends only the estimate of the first event.
- Morph bills the last two cases by an estimate of its own, about one token per 3 characters of the prompt. Example: 13,107 input for a prompt of about 2,850 tokens. See [vendor_quirks.md](vendor_quirks.md), section 13.

What Baseten bills for a stream that was cut has not been compared with its own usage report.

### Sampling fields at OpenAI

These answers were measured on luna and sol on 2026-10-06, while the model reasons, which is its default:

- `temperature`: 400 `'temperature' does not support 0.7 with this model. Only the default (1) value is supported.`
- `top_p`: 400 `'top_p' is not supported with this model`
- `logprobs`: the same 400.
- A value of 1 is accepted for `temperature` and for `top_p`.
- All of these fields are accepted with `reasoning_effort: "none"`.

### Fields that only OpenAI reads

pathway handles these fields as follows:

- `web_search_options` is a 400 before the dial where the `denied_tools` of the route lists it. The catalog of Grove has a Denied Tool row for it at OpenAI.
- `cachekey` sets `prompt_cache_key` to the tenant when `isolate_caches` is on.
- The other fields are not handled.

### Vendor account out of credit

When the account behind the key of the gateway is out of credit, `retry` does these steps:

1. It reads the answer as the `quota` that it is. Anthropic reports a 400 `credit balance`, and `retry` reads that in the same way.
2. It retires the key for the rest of the request and tries the next key of the ring.
3. If the ring has no key left, it gives the client the gateway's 502 `upstream unavailable`. This answer says nothing about the account of the gateway.
4. It writes the first 512 bytes of each refusal to the error log, on the `upstream failed` line.

The statuses in the table are from the documentation of the vendors (2026-10-12). They are not yet measured through a gateway.

### Remote image URLs

DeepSeek downloads the image itself. These results were measured on 2026-10-05:

- A Pexels photo was a 400 `unsupported image` 9 times in 12. Pexels serves AVIF to an `Accept` that offers it, and JPEG otherwise. DeepSeek accepts JPEG, PNG, GIF and WebP only, and judges by the bytes of the file ([its guide](https://api-docs.deepseek.com/guides/vision)).
- With `fm=jpg` in the URL, 8 of 8 were accepted.
- A Wikimedia PNG is a 400 `Failed to download image`.
- The image as base64 is accepted.
- Only flash reads images. pro answers 200 and says that it cannot see an image.

### Deferred tools at Morph

- Morph accepts `defer_loading` and ignores it. A deferred tool is in the prompt anyway: the model lists it when asked which tools it has (2026-11-09).
- Morph accepts the search tool and does not run it.
- pathway does not handle this, because there is nothing to defer to. Thus `fold_tool_changes` adds the tool immediately, and the prompt cache of Morph misses on that one request.

### Cache read counts

Each of these upstreams counts a cache read beside `input_tokens`. Morph counts it as Anthropic counts it. All measurements are from 2026-12-02.

| Upstream | Measurement |
|---|---|
| DeepSeek | One request answered 2847 plain, then 159 with 2688 read. The first and the last event of a stream carry the same counts. |
| Baseten | One request answered 7637, then 213 with 7424 read. The first and the last event of a stream carry the same count, the one its plain answer gives (2831). |
| Morph | One request sent twice answered `input_tokens` 8899 then 195, and `cache_read_input_tokens` 0 then 8704. Its chat shape answered `prompt_tokens` 8899 with 8704 cached. |

Morph has two more properties:

- `cache_creation_input_tokens` is always 0.
- The `message_start` of a stream carries an estimate from the length of the prompt, and no cache bucket. It carried 9813 for a prompt that its last event counts as 79 with 2752 read, and 4698 for a prompt of 8899.

Metering handles this for every upstream. It reads the usage as the usage of Anthropic itself: the prompt is `input_tokens` plus the cache read plus the cache write. When the last usage line of a stream counts a prompt, each counter that it carries replaces the counter of the first line (`domain.ParseSplitUsage`).

### Run tags at Morph

- The tags belong to the scheduler of Morph. Its reference says that the scheduler reads them for Kimi K3.1 only.
- Requests that share an id are scheduled as one run. A `run_final` call releases the run without a call to the model.
- `morph-glm53flash` and `morph-dsv41flash-1017` answered a `run_final` call as any other call, with tokens (2026-11-17).
