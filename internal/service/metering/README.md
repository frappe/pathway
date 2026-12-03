# service/metering: usage, counters, cost and the spool

## Purpose

This package records the usage of each request. It writes one usage record for each request in a single transaction, so a usage drain never contains half of a record. It reads the token counts from the response, counts them under the counters that Grove prices, and calculates the cost. It does not set prices: Grove pushes the pricing and the counter table.

Main sections:

- [Usage source](#usage-source)
- [Usage shapes](#usage-shapes)
- [Counters](#counters)
- [Prompts above a threshold](#prompts-above-a-threshold)
- [Cost](#cost)
- [Single write for each request](#single-write-for-each-request)
- [Configuration](#configuration)
- [The spool](#the-spool)

## Usage source

pathway reads the usage from the response body. The `Content-Type` of the response selects one of two methods.

### Event stream

pathway reads an event stream (`text/event-stream`) line by line. It keeps the last line that contains `"usage"`. In an OpenAI stream, this line is the final frame. A streaming request has this line only because the `streamusage` transform forces `stream_options.include_usage` on the request.

pathway also sends `continuous_usage_stats` to an engine, to Baseten and to Morph. With this option, each chunk carries the count so far. Thus if a stream is cut, pathway meters it by the last chunk that arrived whole.

A cut stream from these upstreams has reported nothing at that time:

- OpenAI
- DeepSeek
- The GLM models of Morph, which ignore the option

### Any other body

Any other body is one document. pathway keeps it whole and never splits it into lines. The reason is that OpenAI prints a body that is not streamed over many lines. The line that names `"usage"` is then `  "usage": {`, and that line holds none of the counts.

### Bodies larger than 1 MiB

For both methods, pathway holds at most 1 MiB. Past 1 MiB it holds only the tail of the body. The tail is not a full document. Thus `ParseUsage` reads the last `"usage":` object in the tail. A long body, or a body that carries logprobs, is still metered.

### First and last usage line

pathway keeps the first line that contains `"usage"` together with the last line. The reason is that an Anthropic stream splits its counts:

- `message_start` carries the prompt and its cache buckets.
- `message_delta` carries the output.

`domain.ParseSplitUsage` reads the two lines as one usage. The last line is the running total of the upstream. The checks are in this order:

1. If the first line has nothing to read, pathway ignores it and uses the last line. An example is the `"usage":null` chunks of OpenAI.
2. If the stream ended before its last line, the request has the first line only, and pathway counts it by that line. This occurs when a client left.
3. If the last line counts no prompt, the prompt of the first line stays whole. The last line counts no prompt when its prompt counters are absent or all zero. The last line of Anthropic itself carries the output only.
4. If the last line counts a prompt, each prompt counter that it carries replaces the counter of the first line. A prompt counter that the last line leaves out keeps the value of the first line.
5. Each other count is the larger of the two lines. `Total` is raised to `Prompt + Completion`.

pathway does not use the larger of each prompt counter, because that value is not always the prompt:

- The first line of Morph is an estimate that can be higher than the count.
- A first line can hold the full prompt where the last line splits the cache read out of it.

pathway reads the first line and the last line only. A vendor that splits its counts three ways needs a merge for each event.

### Compression

pathway never asks the upstream to compress. It drops `Accept-Encoding` from the request to the upstream. The usage tee cannot read a gzip body, so such a request would be metered as zero tokens.

## Usage shapes

vLLM answers in the OpenAI shape on `/v1/chat/completions` and in the Anthropic shape on `/v1/messages`. The two shapes give "input tokens" different meanings.

| Count | OpenAI | Anthropic |
|---|---|---|
| prompt | `prompt_tokens`. It includes the cache. | `input_tokens`. It excludes the cache. |
| cached | `prompt_tokens_details.cached_tokens` | `cache_read_input_tokens` |
| total | `total_tokens` | absent |
| written | `prompt_tokens_details.cache_write_tokens`. It is inside the prompt. | `cache_creation_input_tokens`. The hour part is under `cache_creation.ephemeral_1h_input_tokens`. |

pathway normalises both shapes to one meaning:

- `Prompt` is the full input that was processed.
- `Total` is `Prompt + Completion`.
- `Cached ⊆ Prompt`: the cached tokens are a part of the prompt.
- A cache creation is a write. Thus it is in `Prompt` but not in `Cached`.
- The billable count is `Total - Cached` on both shapes.

## Counters

### Flat fields

pathway writes each metric as a flat field, one time for each key and day. The flat field does not name the model. The pricing identifies the model: pathway writes each priced counter again as `p:<pricing id>:<counter>`, and a pricing belongs to one model. pathway does not write a zero value. A field that never changed does not appear.

### Counter table

In addition to the display fields, pathway writes the counters that Grove's table names. These are the counters that are priced. Each pricing carries the table (`pricing.counters`, `domain.CounterTable`). The table has root rows and derived rows.

A root row is a bucket that the response fills:

- `prompt_tokens`: the whole prompt
- `cached_tokens`
- `cache_write_tokens`: the five-minute writes on the Anthropic shape, and every write on the OpenAI shape
- `cache_write_1h_tokens`
- `audio_tokens`
- `completion_tokens`: the whole completion
- `completion_audio_tokens`
- `request_count`

A derived row is a root plus a prompt-size threshold (`base`, `min_prompt_tokens`). At present the derived rows are the four `*_above_272k` counters.

The mapping from a bucket to its root is in code (`metering.UsageFields`). All other properties of a counter come from the pushed row.

A pricing that Grove pushed without a table, or no pricing, gives an empty table. With an empty table, pathway counts each bucket under its root and prices nothing. A gateway never meters such a request, because routing serves no row that lacks a pricing or a table (see [Routing](../routing/README.md)).

### Parts of a counter

Counting records what the vendor reports. Charging subtracts (`CounterTable.Cost`). pathway charges the rate of a counter on the amount that its parts left of it. It charges each part at the rate of the part. Thus each token is billed one time.

The `part_of` of a root row names its container:

| Container | Parts |
|---|---|
| `prompt_tokens` | `cached_tokens`, `cache_write_tokens`, `cache_write_1h_tokens`, `audio_tokens` |
| `completion_tokens` | `completion_audio_tokens` |

The parts of a derived row are the parts of its base at the same threshold.

### Audio counters

| Counter | Source | Limit |
|---|---|---|
| `audio_tokens` | The audio part of the prompt: `prompt_tokens_details.audio_tokens` on a chat, `input_token_details.audio_tokens` on a token-shaped transcription. | Capped at what the cache left. |
| `completion_audio_tokens` | The audio part of the completion: `completion_tokens_details.audio_tokens`. | Capped at the completion. |
| `audio_seconds` | The `{"type":"duration","seconds":N}` usage of a transcription, or the top-level `duration` of a `verbose_json` body. | A display field. It is not priced. |

A `verbose_json` body carries no usage. Thus a duration-shaped transcription, a translation and a realtime session bill `request_count` only.

### Cache buckets larger than the prompt

If the cache buckets exceed the prompt, pathway cannot credit them. The whole prompt bills as plain. pathway logs this one time for each model.

## Prompts above a threshold

A vendor can charge more for the whole request when the prompt is larger than a set size. For OpenAI, the size is 272 000 tokens. Two rules apply, one for counting and one for charging. Each rule works without knowledge of the other.

### Counting

`metering.landed` applies these rules. The prompt size is the plain, cached, written and audio tokens together.

1. The prompt size can be strictly more than the threshold of a derived row. Then pathway counts each root bucket under its derived row instead of the root. It uses the derived row with the highest such threshold. This applies to the flat field and to the per-pricing field.
2. pathway reads only the table of the pricing for this rule. It does not read the rates.
3. A root with no derived row at that threshold stays under the root. The derived row of a container gets what is left after the parts that stayed.

Hour writes and audio have one rate at any prompt size and no derived row. Thus those tokens of a long request stay with the base counters:

- pathway counts the hour writes and the prompt audio in `prompt_tokens`.
- pathway counts the audio output in `completion_tokens`.
- pathway counts only the remainder above 272k.

Example: a prompt of 300 000 tokens with 10 000 hour writes gives `prompt_tokens_above_272k` 290 000 and `prompt_tokens` 10 000.

`total_tokens` holds every request.

### Charging

`CounterTable.Rate` applies these checks in order:

1. If the pricing holds a rate for the counter, pathway charges the counter at its own rate.
2. If the pricing holds no rate for a derived counter, pathway charges it at the rate of its base counter. Example: with no `prompt_tokens_above_272k` rate, the `prompt_tokens` rate applies.

Thus a pricing without rates for the derived counters charges the base rates at any prompt size.

Grove prices a usage drain from the same table and with the same rate rule. Thus Grove and pathway price the same amounts at the same rates.

### New brackets and new roots

- A new bracket is a set of rows in the push. It does not need a pathway release.
- A new root, such as a vendor fee reported in `usage`, needs one parser line that fills its bucket, and its row.

## Cost

pathway writes the cost together with its counters, and tags the cost with the pricing that charged it.

- The route carries the pricing in force.
- A price change takes effect with the push that carries it.
- pathway charges a request by the pricing that its gateway held.

### Price of a request

pathway prices a request in this order:

1. It reads the usage of the response into the root buckets (`metering.UsageFields`). See [Usage source](#usage-source).
2. It moves each bucket to the counter for the prompt size (`metering.landed`). See [Counting](#counting).
3. For each counter of the table, it takes the count that the parts of the counter left (`CounterTable.Cost`). See [Parts of a counter](#parts-of-a-counter).
4. It multiplies that amount by the rate of the counter (`CounterTable.Rate`). See [Charging](#charging). It truncates the result for each counter.
5. The cost is the sum of the results (Σ counter × rate), in nano-USD.

### Write script

One Lua script runs for each request. It does these steps in order:

1. It runs HINCRBY for every counter.
2. It runs HINCRBY for each priced counter again as `p:<pricing id>:<counter>`.
3. It adds `cost` and `p:<pricing id>:cost`.
4. It runs `HINCRBY key:<hash> spent:<YYYY-MM> cost`. The month is the UTC month in which the request lands. For a key whose `budget_window` is `total`, the field is `spent:total`.
5. It runs `HSET key_spent key_balance` on the usage hash. The balance is `budget − spent`. It is negative when the key is overspent. The last writer wins.

These rules follow from the script:

- A usage drain never contains a counter without its cost, or a cost without the spend that it moved.
- The usage pull prices each `p:<pricing id>` group with the table of that same pricing. Thus Grove and pathway can disagree only if they hold different rates for one pricing id.
- The spend moves only on a key that Grove has pushed.

## Single write for each request

The adds of the script are not safe to run two times. Thus the script starts with `SET accrued:<request id> NX EX 604800`. If the marker is already there, the script writes nothing. This is the `onceScript` of the store. The count of an attempt of a vendor key also goes through `onceScript`.

A request can be sent two times in two cases:

- The client of the store sends a command again when it lost the reply. The cause is a read timeout or a closed connection.
- The spool replays a line whose first write ran but answered with an error.

The gateway creates the request id, so a caller cannot name one. pathway refuses an accrual with no request id, because it would share its marker with every other such request.

## Configuration

- `--enable-prompt-tokens-details` is a start flag of the engine. `cached_tokens` is non-zero only when the engine was started with this flag. Without the flag, every request bills as uncached.
- `usage_spool` and `usage_spool_max_bytes` control the spool. See [The spool](#the-spool).

## The spool

A request can finish while the store is down. New requests already get 503 at admission. pathway cannot write the usage of the finished request to the store, so it keeps the usage in the spool.

pathway adds to the spool in these steps:

1. It appends the usage as one JSON line to `usage_spool`. The line is `{"id": "<request id>", "prefix", "fields", "cost", "key", "budget", "at", "tries"}`.
2. It fsyncs the file.

The gateway replays the spool in these steps:

1. At start, and every 5 s while the spool is non-empty, the gateway sends PING to the store.
2. When the store answers, the gateway replays each line through the accrue script.
3. The `accrued:<request id>` marker of the script makes a line that already landed a no-op. Thus a pass that stops half way writes nothing two times. A line whose first write did land is also not written again.
4. The gateway rewrites the file (tmp + rename) with only the lines that still fail.

The spool has these limits:

| Case | Result |
|---|---|
| A line fails five passes while the store answers. | pathway sets it aside in `<usage_spool>.dead` as `{"id", "line", "error"}`. |
| A line does not parse. | pathway moves it to `<usage_spool>.dead` immediately. |
| The spool is past `usage_spool_max_bytes` (1 GiB). | pathway logs the usage and drops it. |
| The store is still down. | pathway counts no tries. |

Spooled usage is lost only if the disk of the box is lost.
