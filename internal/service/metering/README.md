# service/metering: usage, counters, cost and the spool

## Purpose

This package records what a finished request did. For a request that an upstream served, it writes one usage record in a single script. Thus a usage drain never contains half of a record. It reads the token counts from the usage that the proxy captured, counts them under the counters that Grove prices, and calculates the cost. It also moves the failure count of the engine and the token counters of the rate limits. It does not set prices: Grove pushes the pricing and the counter table.

Main sections:

- [Layout](#layout)
- [What a request records](#what-a-request-records)
- [Usage source](#usage-source)
- [Usage shapes](#usage-shapes)
- [Counters](#counters)
- [Prompts above a threshold](#prompts-above-a-threshold)
- [Cost](#cost)
- [Single write for each request](#single-write-for-each-request)
- [Configuration](#configuration)
- [The spool](#the-spool)

## Layout

| File | What it owns |
|---|---|
| `metering.go` | `Record`, the counters of a request (`UsageFields`, `landed`), the cost (`PricedFields`), the token debit and the hop outcome. |
| `spool.go` | The spool file, its replay and its dead lines. |
| `metering_test.go`, `spool_test.go` | The tests. |

## What a request records

The `meter` stage of a gateway calls `Record` one time when a request ends. It also runs when the client left or the upstream failed. `Record` does these steps in order:

1. It moves the failure count of the engine or the ingress that the request dialed. See [Hop outcome](#hop-outcome).
2. It stops here if the report names no key, or if the upstream did not serve the request. An upstream served a request when its status is 101 or 2xx. A refusal, a 5xx or no answer counts no usage and no `request_count`.
3. It builds the counters and the cost. See [Counters](#counters) and [Cost](#cost).
4. It writes them to the store with the accrue script. If the store returns an error, it logs `usage not recorded; spooled` and adds the record to [the spool](#the-spool).
5. It adds `total_tokens` to the token counters of the rate limits. See [Token debit](#token-debit).

`Record` logs its errors and returns none of them, because the request is already over.

A stream that an upstream began with a 200 and then cut is a served request. pathway counts the usage that arrived.

### Hop outcome

`Record` scores the engine URL of the hop for [passive ejection](../routing/README.md#passive-ejection). A hop to a vendor has no target, so pathway does not score it.

| Outcome of the hop | Effect |
|---|---|
| The ingress answered with `X-Grove-Reason: no-replica` | None. |
| The upstream broke off its body or went silent after its headers | One failure. |
| No status, and the client did not leave first | One failure. |
| Status 502, 503 or 504 | One failure. |
| Any other status below 500 | The failure count is cleared. |
| No status because the client left, or any other 5xx | None. |

The `fallback` stage calls `Record` for a model that it moved off, with the target and the outcome only. Thus that call scores the hop and counts no usage.

### Token debit

After the write, `Record` adds the `total_tokens` of the request to each `total_tokens` limit that the request ran under. The holders are the team and the key, for the model that answered. See [Rate limiting](../admission/README.md#rate-limiting).

- The debit lands in the window in which the answer ended.
- The debit is the full total. It includes cached tokens.
- pathway does not spool the debit. A replay would land in a window in which the tokens were not used.
- If the store returns an error, pathway logs `token limits not debited` and does not retry.

## Usage source

The usage tee of the `proxy` package reads the usage from the response body as the body goes to the client. It does not change the body. The `Content-Type` of the response selects one of two methods. A 101 response has no tee and thus no usage.

### Event stream

The tee reads an event stream (`text/event-stream`) line by line. It keeps the last line that contains `"usage"`. In an OpenAI stream, this line is the final frame. A streaming request has this line only because the `streamusage` transform forces `stream_options.include_usage` on the request.

pathway also sends `continuous_usage_stats` to an engine, to Baseten and to Morph. With this option, each chunk carries the count so far. Thus if a stream is cut, pathway meters it by the last chunk that arrived whole. If the stream is cut inside a line, the tee keeps that part of a line only when its usage object is whole.

A cut stream from these upstreams has reported nothing at that time:

- OpenAI
- DeepSeek
- The GLM models of Morph, which ignore the option

### Any other body

Any other body is one document. The tee keeps it whole and never splits it into lines. The reason is that OpenAI prints a body that is not streamed over many lines. The line that names `"usage"` is then `  "usage": {`, and that line holds none of the counts.

The tee keeps a document only if it contains `"usage"`.

### Bodies larger than 1 MiB

For both methods, the tee holds at most 1 MiB. Past 1 MiB it holds only the tail of the body. The tail is not a full document. Thus `ParseUsage` reads the last `"usage":` object in the tail. A long body, or a body that carries logprobs, is still metered.

### First and last usage line

The tee keeps the first line that contains `"usage"` together with the last line. The reason is that an Anthropic stream splits its counts:

- `message_start` carries the prompt and its cache buckets.
- `message_delta` carries the output.

`domain.ParseSplitUsage` reads the two lines as one usage. The last line is the running total of the upstream. The checks are in this order:

1. If only one usage line arrived, pathway counts the request by that line. This occurs when a client left before the last line.
2. If the first line has nothing to read, pathway ignores it and uses the last line. An example is the `"usage":null` chunks of OpenAI.
3. If the last line has nothing to read, pathway uses the first line.
4. If the last line counts no prompt, the prompt of the first line stays whole. The last line counts no prompt when its prompt counters are absent or all zero. The last line of Anthropic itself carries the output only.
5. If the last line counts a prompt, each counter that it carries replaces the counter of the first line. A counter that the last line leaves out keeps the value of the first line.
6. The completion, the audio of the completion and the seconds are each the larger of the two lines. `Total` is raised to `Prompt + Completion`.

pathway does not use the larger of each prompt counter, because that value is not always the prompt:

- The first line of Morph is an estimate that can be higher than the count.
- A first line can hold the full prompt where the last line splits the cache read out of it.

pathway reads the first line and the last line only. A vendor that splits its counts three ways needs a merge for each event.

### Compression

pathway never asks the upstream to compress. It drops `Accept-Encoding` from the request to the upstream, and its transport adds none. The usage tee cannot read a gzip body, so such a request would be metered as zero tokens.

## Usage shapes

vLLM answers in the OpenAI shape on `/v1/chat/completions` and in the Anthropic shape on `/v1/messages`. The two shapes give "input tokens" different meanings.

| Count | OpenAI | Anthropic |
|---|---|---|
| prompt | `prompt_tokens`. It includes the cache. | `input_tokens`. It excludes the cache. |
| completion | `completion_tokens` | `output_tokens` |
| cached | `prompt_tokens_details.cached_tokens` | `cache_read_input_tokens` |
| total | `total_tokens` | absent |
| written | `prompt_tokens_details.cache_write_tokens`. It is inside the prompt. | `cache_creation_input_tokens`. The hour part is under `cache_creation.ephemeral_1h_input_tokens`. |

pathway reads a usage object as the Anthropic shape when it has `cache_read_input_tokens` or `cache_creation_input_tokens`. It reads any other usage object as the OpenAI shape.

pathway normalises both shapes to one meaning (`domain.Usage`):

- `Prompt` is the full input that was processed. On the Anthropic shape, it is `input_tokens` plus the cache read plus the cache write.
- `Total` is `total_tokens` when the OpenAI shape carries it. If not, it is `Prompt + Completion`.
- `Cached ⊆ Prompt`: the cached tokens are a part of the prompt.
- A cache creation is a write. Thus it is in `Prompt` but not in `Cached`.
- The hour part of the cache write is at most the cache write.

## Counters

### Flat fields

pathway adds each metric to a flat field of the usage hash. The store holds one hash for each key and UTC day. The flat field does not name the model. The pricing identifies the model: pathway writes each priced counter again as `p:<pricing id>:<counter>`, and a pricing belongs to one model. pathway does not write a zero value. A field that never changed does not appear.

Two flat fields are for display only and have no price:

- `total_tokens`: the `Total` of every request
- `audio_seconds`: see [Audio counters](#audio-counters)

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
- `request_count`: 1 for each served request

A derived row is a root plus a prompt-size threshold (`base`, `min_prompt_tokens`). The catalog of Grove holds four derived rows, the `*_above_272k` counters. Grove pushes a derived row inside a pricing only if that pricing has a rate for it.

Each row has these fields:

| Field | Meaning |
|---|---|
| `name` | The name of the counter. |
| `divisor` | The number of units that one rate buys: 1 000 000 for a token counter, 1 for `request_count`. |
| `part_of` | The root row that this row is a part of. See [Parts of a counter](#parts-of-a-counter). |
| `base`, `min_prompt_tokens` | Set on a derived row: its root and its threshold. |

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
| `audio_seconds` | The `{"type":"duration","seconds":N}` usage of a transcription. | A display field. It is not priced. |

A duration-shaped transcription and a realtime session bill `request_count` only.

`domain.ParseUsage` can also read the top-level `duration` of a `verbose_json` body that has no usage object. The usage tee does not keep such a body, because the body does not contain `"usage"`. Thus the request counts `request_count` only, and no `audio_seconds`.

### Cache buckets larger than the prompt

If the cached tokens and the cache writes together exceed the prompt, pathway cannot credit them. It counts no cached tokens and no cache writes, so the whole prompt bills as plain. pathway logs this one time for each model in the life of the process.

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

Example: a prompt of 300 000 tokens with 10 000 hour writes gives `prompt_tokens_above_272k` 290 000, `prompt_tokens` 10 000 and `cache_write_1h_tokens` 10 000.

A pricing whose table has no derived rows counts every request under the roots.

### Charging

`CounterTable.Rate` applies these checks in order:

1. If the pricing holds a rate for the counter, pathway charges the counter at its own rate. A rate of 0 is a rate.
2. If the pricing holds no rate for a derived counter, pathway charges it at the rate of its base counter. Example: with no `prompt_tokens_above_272k` rate, the `prompt_tokens` rate applies.
3. A root counter with no rate costs nothing.

Grove prices a usage drain with the same parts rule and the same rate rule. Thus Grove and pathway price the same amounts at the same rates.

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
4. It multiplies that amount by the rate of the counter and divides by the `divisor` of the counter (`CounterTable.Rate`). See [Charging](#charging). It truncates the result for each counter.
5. The cost is the sum of the results, in nano-USD.

Example: a request with 1 000 prompt tokens, of which 400 are cached, and 200 completion tokens. The rates are in nano-USD for each 1 000 000 tokens.

| Counter | Count | Amount that is charged | Rate | Result in nano-USD |
|---|---|---|---|---|
| `prompt_tokens` | 1 000 | 600 | 3 000 000 000 | 1 800 000 |
| `cached_tokens` | 400 | 400 | 300 000 000 | 120 000 |
| `completion_tokens` | 200 | 200 | 15 000 000 000 | 3 000 000 |

The cost is 4 920 000 nano-USD, which is 0.00492 USD.

`metering.PricedFields` then adds these fields to the record:

- `p:<pricing id>:<counter>` for each counter of the table that is more than 0
- `cost` and `p:<pricing id>:cost`, when the cost is not 0

### Write script

One Lua script (`accrueScript`) runs for each request. It does these steps in order:

1. It reads the `team` of the key record. If the usage hash of the key and the day has a different `team`, it sets that hash aside first. It writes `team` on the usage hash. See [Usage counters](../../repository/redis/README.md#usage-counters).
2. It runs HINCRBY for every field of the record: the flat counters, the `p:<pricing id>:<counter>` fields, `cost` and `p:<pricing id>:cost`.
3. It stops here if the store does not hold the key record.
4. It runs `HINCRBY key:<hash> spent:<YYYY-MM> cost`. For a key whose `budget_window` is `total`, the field is `spent:total`.
5. It runs `HSET key_spent key_balance` on the usage hash. The balance is `budget − spent`. It is negative when the key is overspent. The last writer wins.

The day of the usage hash and the month of the spend field are the UTC day and month in which the script runs.

These rules follow from the script:

- A usage drain never contains a counter without its cost, or a cost without the spend that it moved.
- The usage pull prices each `p:<pricing id>` group at the rates of that same pricing. Thus Grove and pathway can disagree only if they hold different rates for one pricing id.
- The spend moves only on a key that Grove has pushed.

## Single write for each request

The adds of the script are not safe to run two times. Thus the script starts with `SET accrued:<request id> NX EX 604800`. If the marker is already there, the script writes nothing. This is the `onceScript` of the store. The count of an attempt of a vendor key also goes through `onceScript`.

A request can be sent two times in two cases:

- The client of the store sends a command again when it lost the reply. The cause is a read timeout or a closed connection.
- The spool replays a line whose first write ran but answered with an error.

The gateway creates the request id, so a caller cannot name one. The store refuses an accrual with no request id, because it would share its marker with every other such request.

## Configuration

- `--enable-prompt-tokens-details` is a start flag of the engine. `cached_tokens` is non-zero only when the engine was started with this flag. Without the flag, every request bills as uncached. Grove starts each vLLM engine with the flag.
- `usage_spool` is the path of the spool file. The default is `/var/lib/pathway/usage-spool.jsonl`.
- `usage_spool_max_bytes` is the size limit of the spool file. The default is 1 GiB.

Both keys are in the tunables file. See [The spool](#the-spool).

## The spool

A request can finish while the store is down. New requests already get 503 at admission. pathway cannot write the usage of the finished request to the store, so it keeps the usage in the spool. Only a gateway has a spool. An ingress records no usage.

pathway adds to the spool in these steps:

1. It appends the usage as one JSON line to `usage_spool`. The line is `{"id": "<request id>", "prefix", "fields", "cost", "key", "budget", "at", "tries"}`.
2. It fsyncs the file.

The gateway replays the spool in these steps:

1. At start, and every 5 s, the gateway reads the spool. If the spool has lines, the gateway sends PING to the store.
2. When the store answers, the gateway replays each line through the accrue script.
3. The `accrued:<request id>` marker of the script makes a line that already landed a no-op. Thus a pass that stops half way writes nothing two times. A line whose first write did land is also not written again.
4. The gateway rewrites the file (tmp + rename) with only the lines that still fail. If no line is left, it removes the file.

A replayed line lands in the UTC day and month of the replay, not of the request.

The spool has these limits:

| Case | Result |
|---|---|
| A line fails five passes while the store answers. | pathway sets it aside in `<usage_spool>.dead` as `{"id", "line", "error"}`. |
| A line does not parse. | pathway moves it to `<usage_spool>.dead` immediately. |
| The line would take the spool past `usage_spool_max_bytes`. | pathway logs `usage dropped` and drops the usage. |
| pathway cannot write the line to the file. | pathway logs `usage dropped` and drops the usage. |
| The store is still down. | pathway counts no tries. |
| The store stops in the middle of a pass. | The pass ends. The lines that are left stay, and pathway counts no try for them. |

### Dead lines

`GET /grove-admin/usage` returns the dead lines as `dead` and the counts of the spool as `spool`:

```json
{"drains": {}, "dead": [{"id": "<request id>", "line": "<the spooled line>", "error": "<the last error>"}], "spool": {"depth": 0, "replayed": 12, "dropped": 0, "dead": 1}}
```

- `depth` is the number of lines that wait in the spool. The other three counts start at 0 when the process starts.
- Grove records a dead line as usage, under the drain id `dead:<request id>`. If Grove cannot read the line, it keeps the line as Stuck Usage.
- Grove then names the id in the `dead` list of `POST /grove-admin/usage/ack`, and pathway removes the line from the `.dead` file.

Usage that is in the spool or in the `.dead` file is lost only if the disk of the box is lost.
