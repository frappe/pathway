# transport/http/middleware: the request chain

## Purpose

This package holds every stage of the request chain. Each stage is one middleware, registered by name. pathway runs the stages in the order of a list, so new behavior is a new file and a name in that list. The stages decide about a request and prepare it. They do not forward it: [proxy](../proxy/README.md) does that at the end of the chain.

Main sections:

- [The chain](#the-chain): the order of the stages, and an index of them.
- [Stages](#stages): what each stage reads, writes and refuses.
- [Multipart bodies](#multipart-bodies) and [Realtime sessions](#realtime-sessions): requests with no JSON body.
- [Payload log](#payload-log): the log of prompts and outputs.
- [Correlation](#correlation): the request id, the access line and the attempt lines.
- [Add a middleware](#add-a-middleware) and [Offload a decision to another service](#offload-a-decision-to-another-service).
- [Constraints](#constraints).

Terms in this file:

- The hop is the request that pathway sends to the upstream.
- A surface is the base path that a client uses: `/openai` or `/anthropic`.
- The access line is the one line per request in the access log.
- A vendor row is a route with `kind: "provider"`. Its upstream is a vendor.

## The chain

pathway runs the gateway stages in this order, from the first to the last. The order is `GatewayChain` in `middleware.go`. The diagram is in the [root README](../../../../README.md#the-request-path).

```
recover → accesslog → drain → auth → quota → body → modelaccess → payloadlog → route → meter → fallback → retry → transform → upstreamauth
```

| Stage | Purpose |
|---|---|
| [`recover`](#recover) | Turns a panic into a 500, so that no stage below can drop a connection. |
| [`accesslog`](#accesslog) | Creates the request id, times the request, and writes the one durable line per request. |
| [`drain`](#drain) | Refuses new requests with 503 while pathway shuts down. |
| [`auth`](#auth) | Resolves the bearer to a key and its groups, once. |
| [`quota`](#quota) | Checks the geography pin and the credit of the key. |
| [`body`](#body) | Reads the body within limits, and takes `model` and the session hint from it. |
| [`modelaccess`](#modelaccess) | Checks that the key can use the model, then counts the rate limits on the model. |
| [`payloadlog`](#payloadlog) | Logs the prompt and the output of a key that has `log_payloads` on. |
| [`route`](#route) | Selects an upstream and claims an in-flight slot on it. |
| [`meter`](#meter) | Releases the slot and records usage, in a `defer`. |
| [`fallback`](#fallback) | Runs the stages below it again on the next model in `fallbacks`. |
| [`retry`](#retry) | Runs the stages below it again with a different vendor credential. |
| [`transform`](#transform) | Applies the registered body rewrites. |
| [`upstreamauth`](#upstreamauth) | Sets the forwarding headers and the auth of the target. |

### Order rules

The order is important in two places:

- `drain` is above `auth`. Thus a gateway that restarts gives the same answer whether the key of the caller is good or not.
- `meter` is directly below `route`, because `route` claims a slot and every stage below it must give that slot back.

### Ingress chain

The ingress chain uses the same mechanism. It has six entries. `ingressauth` and `pick` take the place of the gateway stages from `auth` to `transform`.

```
recover → accesslog → drain → ingressauth → pick → upstreamauth
```

## Stages

The request state is the `State` struct in `state.go`. `accesslog` creates it, and each stage gets it with `From(r)`. Names such as `Identity` and `Decision` below are fields of `State`.

Each stage has the same three items:

- Reads: the inputs of the stage.
- Writes: the fields of the request state that the stage sets.
- Refuses: when the stage ends the request, and with which status.

### `recover`

`recover` turns a panic into a 500, so that no stage below it can drop a connection.

- Reads: nothing.
- Writes: nothing.
- Refuses: 500 after a panic in a stage below it.

### `accesslog`

`accesslog` creates the request id, times the request, and writes the one durable line per request. See [Correlation](#correlation).

- Reads: the `X-Grove-Metadata` header.
- Writes: it creates the request state, and sets `RequestID`, `Started` and `Meta`.
- Refuses: 400 if `X-Grove-Metadata` is not valid. See [Caller tags](#caller-tags).

### `drain`

`drain` refuses new requests while pathway shuts down.

- Reads: the drain flag and the maintenance setting of the process.
- Writes: nothing.
- Refuses: 503 `gateway is restarting, retry shortly` with `Retry-After: 5` while pathway shuts down. 503 `gateway is under maintenance, retry shortly` with `Retry-After: 30` while pathway is in maintenance.

### `auth`

`auth` resolves the caller once: the bearer, then the key, then the groups.

- Reads: the key of the caller, in `x-api-key` or as a Bearer.
- Writes: `Identity`.
- Refuses: 401 if there is no key or the key is unknown. 503 if the store is unreadable.

### `quota`

`quota` checks the geography pin and the credit of the key.

- Reads: `Identity`.
- Writes: nothing.
- Refuses: 403 if the key is pinned to a different geography. 402 if the credit flag that Grove pushed is set, or if the cap of the key is spent.

### `body`

`body` does a bounded read and a JSON decode of the body, or a streaming parse of a form. It takes `model` and the session hint from the body.

- Reads: a JSON body, a form (see [Multipart bodies](#multipart-bodies)), or the query of an upgrade (see [Realtime sessions](#realtime-sessions)).
- Writes: `Model` and `Session`. For a JSON body, also `Body`, `Raw` and `Fallbacks`. For a form, also `Form`.
- Refuses:
  - 400 if the body is not a JSON object.
  - 400 if there is no `model` in the body, in the form, or in the query of an upgrade.
  - 400 if `fallbacks` is not a list of at most 3 names.
  - 413 if the body is larger than `max_body_bytes`.
  - 408 if the body is not all here within 60s. See [Body read deadline](#body-read-deadline).

### `modelaccess`

`modelaccess` checks `CanUse` for the key and the model. Then it counts the rate limits on the model.

- Reads: `Identity`, `Model` and `Fallbacks`.
- Writes: `OverLimit`, when it holds a 429.
- Refuses:
  - 401 if the key is revoked.
  - 403 if `CanUse` is false.
  - 429 with `Retry-After` if the model is over a rate limit.
  - 503 if the store is unreadable.

If the body names any `fallbacks`, `modelaccess` holds the 429. `route` then asks the models in `fallbacks` first.

### `payloadlog`

`payloadlog` logs the prompt as the client sent it and the output as the client received it. It writes one line per request to `GROVE_PAYLOAD_LOG`. It runs only if that file is set and `log_payloads` of the key is on. See [Payload log](#payload-log).

- Reads: `Identity`, `Raw`, `Form`, and the response as it passes.
- Writes: nothing.
- Refuses: never.

### `route`

`route` selects an upstream by surface, sticky session, region, capacity and least in-flight. It waits up to `capacity_wait` for room. It claims an in-flight slot, except on a vendor row.

- Reads: `Identity`, `Model`, `Session`, `Body` and `OverLimit`.
- Writes: `Decision`, and `Fallback` when a fallback model takes the request.
- Refuses:
  - 429 if every replica of the model is at capacity after the wait.
  - 503 if the model has no healthy placement, or the store is unreadable.
  - 404 if the model does not serve the path on this surface, or does not take an input that the request carries.
  - 400 if the model does not run a tool that the request names.

If `route` cannot place the model, or `modelaccess` held a 429 for it, `route` asks the models in `fallbacks` first.

### `meter`

`meter` releases the in-flight slot and records usage. It does this in a `defer`, so it runs on a disconnect, a panic and a dead upstream alike.

- Reads: `Identity`, `Decision` and `Outcome`.
- Writes: nothing.
- Refuses: never.

### `fallback`

`fallback` runs the stages below it again on the next model in the `fallbacks` of the body. It does this when the model that serves cannot serve (`domain.MovesModel`):

- A 5xx
- A timeout
- A retired model
- A key failure that `retry` could not rotate away

See [Fallback models](../../../service/routing/README.md#fallback-models).

- Reads: `Fallbacks` and `Outcome`.
- Writes: `Fallback` and `Decision`. It also sets `X-Grove-Fallback` on the response.
- Refuses: never. If no model is left, the client gets the last answer.

### `retry`

`retry` runs the stages below it again with a different credential when the answer of a vendor is the fault of the key (`domain.Rotates`):

- A rate limit
- A rejected key
- An exhausted account
- A model or a region that the key is refused

`retry` counts every attempt against its key.

- Reads: `Decision`, `Raw` and `Outcome`.
- Writes: the key in `Decision`, and the class in `Outcome`.
- Refuses: 502 `upstream unavailable` if every key fails with `credential` or `quota`. See [Failure classes](#failure-classes).

### `transform`

`transform` applies the registered body rewrites. It encodes the body again only if a rewrite changed something.

- Reads: `Body` and `Decision`.
- Writes: `Body`. It also sets `X-Grove-Changed` on the response (see [Headers](../README.md#headers)).
- Refuses: 500 if a rewrite fails.

### `upstreamauth`

`upstreamauth` sets the forwarding headers. Then it sets the auth of the target:

- For an engine: the internal key of the engine, and the ingress headers (`engineAuth`).
- For a vendor: the key of the vendor, in the scheme of the vendor (`vendorAuth`).

It also removes the client headers that must not go on the hop. See [Headers](../README.md#headers).

- Reads: `Decision`.
- Writes: nothing. It changes only the headers of the request.
- Refuses: never.

## Multipart bodies

`model` decides routing and access. On the multipart endpoints, `model` arrives as a form field and not as a JSON key. The multipart endpoints are:

- `/v1/audio/transcriptions`
- `/v1/audio/translations`
- `/v1/images/edits`
- `/v1/files`

`body` branches on the content type. For a form, it does these steps:

1. It reads the form through a tee and stops at `model`.
2. It hands the request on as the exact bytes that the client sent: the same boundary, the same order of the parts, the same encoding.

pathway never encodes a form again. A form never becomes a `transform.Body`, so the `transform` stage skips it and does not try to serialize a form as JSON.

### Memory use

A threshold bounds the memory, not the size of the file.

- If the client sends `model` before its file, pathway captures almost nothing.
- If the client sends `model` last, pathway must capture everything before it. The capture goes to memory up to 1 MiB, and to a temporary file above that. This is the split of `client_body_buffer_size` in nginx, for the same reason.

The temporary file:

- pathway creates the file in `os.TempDir()` and unlinks it immediately. The descriptor is then the only handle. The space returns when the request ends, also if the process dies first.
- To move the file, set `TMPDIR` on the unit.
- If the spill directory is not writable, pathway logs this once and falls back to memory. `max_body_bytes` still bounds that memory. A full disk is not a sufficient reason to refuse an upload.

### Size limit

If a request announces a `Content-Length` larger than `max_body_bytes`, pathway refuses it before it reads anything. pathway catches a chunked request of that size in the middle of the stream, after `route` already selected the upstream.

### Body read deadline

Only the bytes that `body` reads have a deadline. Every body that `body` reads must arrive within 60 seconds of the headers, or the request gets a 408. This applies to a whole JSON body, and to a form up to its `model`.

The reason is that header timeouts stop at the headers. Without this deadline, a client that sends its body very slowly holds a goroutine and up to `max_body_bytes` of buffer. It holds them for as long as it wants.

The rest of a form streams through `proxy` with no time limit, on purpose. A deadline there would fail inside the hop. A slow client would then look like a failed upstream and count against that upstream.

## Realtime sessions

A WebSocket upgrade is a `GET` with no body. Examples are `/v1/realtime` and a live transcription session. `body` takes the model from the query string, where the OpenAI realtime API puts it (`?model=…`). It takes the session hint from `?user=`. `body` reads no body and restores none, because a `Content-Length` on an upgrade breaks the handshake before it reaches an engine.

All other stages apply without change: pathway resolves the key, checks the grant and selects a route. `/v1/realtime` is not a path that any output claims, so any model can serve it.

`ModifyResponse` skips the usage tee on a `101` on purpose. ReverseProxy needs that body to stay an `io.ReadWriteCloser`, so that it can write back to the engine. A wrapper around the body makes the handshake fail.

### Usage of a realtime session

pathway records the usage at disconnect, not at connect.

- `meter` is deferred. For a hijacked connection, the handler does not return until the session ends. Thus pathway does not bill an open session while it stays open.
- A session is one `request_count`, however long it ran.
- A session has no token counts. After the connection is hijacked, the usage tee sees no frame.

### In-flight slot of a realtime session

pathway holds the in-flight slot for the whole session. The capacity gate was written for requests that take seconds. Thus a long realtime session makes its engine look busier than it is.

## Payload log

The payload log is the one place where pathway keeps customer content and not metadata. For this reason, two settings must both be on:

- The box has `GROVE_PAYLOAD_LOG`.
- The key has `log_payloads`. Grove pushes it on `key:<hash>` from the team of the key. pathway reads it per request, so a change takes effect on the next request.

pathway writes one JSON line per request, when the request ends. A client that disconnected in the middle of a stream still gets a line, with the output that it received.

### Fields of a payload line

The line has these fields, in this order: `rid`, `key`, `team`, `model`, `fallback`, `path`, `status`, `prompt`, `output`, `output_encoding`, `prompt_bytes`, `output_bytes`.

- `rid` joins the line to the access line.
- `fallback` is the model whose output this is, when that model is not the model that the client asked for. Otherwise it is `-`.
- `path` is the path after pathway removes the `/openai` or `/anthropic` base.
- `output_encoding` is present only when it is `base64`.

### Position in the chain

`payloadlog` is between `modelaccess` and `route`.

- A refusal by a stage above it leaves no line. These are 400, 401, 402, 403, 408 and 413, a 429 from a rate limit, and a 503 from `drain` or from an unreadable store.
- A 400 from `route` for a denied tool is below it, so it leaves a line.
- Every request that reaches routing leaves a line, one per request, whatever `fallback` and `retry` did.

### Logged content

| Content | What the log keeps |
|---|---|
| Text | All of it, never truncated. See [Logged text](#logged-text). |
| Inline media | The item as sent, up to 256 KiB. A stand-in above that. See [Logged inline media](#logged-inline-media). |
| A file response | base64 up to 256 KiB. A stand-in above that. See [Logged file responses](#logged-file-responses). |
| An upload | Its form fields, with a stand-in for each file. See [Logged uploads](#logged-uploads). |
| A realtime session | Nothing. After the connection is hijacked, nothing passes the recorder. |
| A secret | Never the secret. Each one becomes `[SECRET:<format>]`. See [Secret redaction](#secret-redaction). |

### Logged text

- `prompt` is the body as the client sent it, before any transform.
- `output` is what the client received, after the model swap, with the error event included.
- pathway never truncates text.
- A stream is its raw `data:` frames, not text that pathway put together again.

### Logged inline media

Inline media is a `data:` URI anywhere, or base64 under `data` or `b64_json`. The base64 keys cover OpenAI `input_audio`, `audio` and generated images, and Anthropic `source`.

pathway keeps an item up to 256 KiB as sent. A larger item becomes a stand-in such as `[media image/png 834512 bytes sha256:9f2c…]`. The stand-in holds the type, the decoded size, and the first 16 hex characters of the hash. That is sufficient to match a file that the customer sends, and pathway does not keep the file.

### Logged file responses

A file response has the type `audio/*`, `image/*`, `video/*` or `application/octet-stream`. Speech is an example.

- Up to 256 KiB, the log holds the file as base64, with `output_encoding: "base64"`.
- Above 256 KiB, the log holds a stand-in such as `[media audio/mpeg 2097152 bytes]`. The recorder stops holding the bytes at the limit.

The client gets every byte in both cases.

### Logged uploads

An upload, such as a transcription, is logged as its form fields in a JSON object. Each file is a stand-in, such as `"file": "[file talk.mp3 audio/mpeg]"`, and never the file.

- pathway sees only the parts before `model`, because the rest streams to the upstream unread.
- `prompt_bytes` is the `Content-Length` of the whole form. It is `-1` when the form is chunked.

### Secret redaction

pathway replaces each secret with `[SECRET:<format>]`, under the labels of OpenRouter (`payloadsecrets.go`). It redacts two groups of formats:

- Every format that the Secrets guardrail of OpenRouter detects ([the list](https://openrouter.ai/docs/guides/features/guardrails/secret-formats)). These are AWS, GitHub, GitLab, OpenAI, Anthropic, OpenRouter, Google, Stripe, Slack, npm, SendGrid, Hugging Face, Databricks, Atlassian, Doppler, Linear, Shopify, Telegram, age, JWTs, Bitcoin extended and Ethereum keys, PEM private keys, PyPI, DigitalOcean.
- The keys of Grove itself (`gr_…`).

Match rules:

- A known prefix followed by at least 16 key characters is a match, whatever the length after that. This is the rule of OpenRouter itself for most formats. Where OpenRouter fixes a length or a marker, this rule matches a superset, so pathway also redacts a key of an unusual size. The minimum of 16 keeps names such as `hf_token` intact.
- Two formats keep a strict shape, because their prefix says too little. Ethereum is `0x` and exactly 64 hex characters. JWT is three parts with dots between them.
- The two Bitcoin WIF formats of OpenRouter are left out on purpose. They have no prefix, only a length and an alphabet that ordinary ids share.
- A `BEGIN … PRIVATE KEY` block that is cut off before its `END` line is redacted to the end of the text.

Where the redaction runs:

- It runs on every string in the prompt, in the output and in the upload fields. In a stream, it runs on each event alone.
- It does not run inside inline media. A base64 image can hold runs that have the shape of a key, and redaction would corrupt the image.
- It does not run on a file response.

What the redaction gets wrong:

- It misses a secret that the model streams across several events.
- It misses anything without a known prefix, such as a password.
- It redacts some text that only has the shape of a secret. An Ethereum transaction hash looks like a private key. OpenRouter accepts the same error.

pathway logs a body with no secret and no large media byte for byte. It encodes a body again if the body has a secret or large media.

### Memory cost

pathway holds a text response in memory until it writes the line. Thus a long stream for a key with `log_payloads` on costs memory equal to its size.

## Correlation

Use this section to follow one request across the logs.

### Request id

Every request gets a `uuid v7` at the point where the access line starts. This includes a request that pathway admits or refuses, a health probe, a scrape, and an admin call. The id is time-ordered and opaque. It is canonical, and it overrides any id that the client sent.

pathway answers the id as `X-Request-Id`, and sends it on the hop under the same name:

- An ingress adopts the id of the gateway and does not create its own.
- vLLM adopts `X-Request-Id` as its own request id.

Thus one grep for the id finds the request in the gateway log, the ingress log and the engine log.

The Anthropic SDK reads `Request-Id`, which pathway never answers. Its `_request_id` is blank.

### Access line fields

The id does not show where the request went. The access line shows it under `rid`: key, team, model, deployment, engine and upstream. The access line also has these fields:

| Field | Meaning |
|---|---|
| `cut` | How the request ended. See [`cut` values](#cut-values). |
| `upstream_rid` | On a vendor row, the id of the vendor itself. It never reaches the client, and the id of pathway never reaches the vendor. |
| `attempts` | How many times pathway dialled an upstream for the request. See [`attempts` values](#attempts-values). |
| `model` | The model that the client asked for. |
| `fallback` | The model that served in its place. `-` when the model that the client asked for served. |
| `served_model` | The id that the upstream answered under, when it is not the id that the client knows. See [`served_model` values](#served_model-values). |
| `failure_class` | What went wrong. See [Failure classes](#failure-classes). |
| `latency`, `gateway`, `hop` | Where the time went. See [Timing groups](#timing-groups). |
| `meta` | The tags of the caller. See [Caller tags](#caller-tags). |

For the attempts before the last one, see [Attempt lines](#attempt-lines).

### `cut` values

`cut` is `-` for a response that finished. Otherwise it names who ended the response:

- `client_left`: the client is gone, or took nothing for the read timeout.
- `upstream_idle`: the upstream was silent for the read timeout.
- `upstream`: the body of the upstream broke off.

pathway cannot tell an upstream that ends a stream early but cleanly from an upstream that finished. That line reads `-`.

### `attempts` values

- 0: pathway refused the request before any dial.
- More than 1: `retry` moved the request to a different vendor key, or `fallback` moved it to a different model.

### `served_model` values

`served_model` is the id that the upstream answered under, when that id is not the one by which the client knows the serving model. Examples are a dated snapshot, or the spelling that a vendor uses for an alias. pathway reads the id from the usage line of the upstream. The field is `-` when the two ids are the same, or when the answer named none.

### Vendor headers on the access line

The access line also holds what the vendor said about the hop in its own headers. No other place shows this. `proxy` removes every upstream header that a client has no use for before the response goes on.

| Field | Meaning |
|---|---|
| `upstream_attempts` | How many times Baseten ran the request on its side (`X-Baseten-Model-Prediction-Attempts`). A value above 1 shows where a slow response spent its time. |
| `retry_after` | On a refusal, the wait that the vendor asked for. |
| `remaining_requests`, `remaining_tokens` | On a refusal, which limit ran out (`x-ratelimit-remaining-*`, `anthropic-ratelimit-*-remaining`). |

These fields are `0` or `-` for an engine, and for a vendor that sends none.

### Failure classes

`failure_class` names what went wrong. There is one name per cause, whichever vendor said it (`domain.FailureClass`). It is `-` when nothing went wrong.

pathway reads the class from the error body of the vendor when `retry` read that body. `retry` reads it for every 4xx of a vendor row. Otherwise pathway reads the class from the status. The reason is that vendors disagree on which status carries which fact.

| `failure_class` | Cause | Result |
|---|---|---|
| `credential` | The vendor rejected the key: a 401, `invalid_api_key`, `authentication_error`, "API key not valid", or a bare 403. | The next key. If every key fails: 502 `upstream unavailable`. |
| `quota` | The account is out of credit or over a cap: a 402, `insufficient_quota`, "credit balance", or "spend limit". | The next key. If every key fails: 502. |
| `model_access` | This key cannot reach the model: `model_not_found`, a `not_found_error` that names a model, or `permission_error`. | The next key. If every key fails: the answer of the vendor. |
| `region_blocked` | The vendor refuses the location of the request: `unsupported_country_region_territory`, or "location is not supported". | The next key. If every key fails: the answer of the vendor. |
| `rate_limit` | A 429, or rate-limit wording at any status except 401 and 403. | The next key. When every key is spent, the ring opens one more time. |
| `model_gone` | The vendor retired the model: a 410, "deprecated", or `model_decommissioned`. | The answer of the vendor, or a fallback model. |
| `transient` | The upstream broke: a 5xx, a connection refused or reset, or a body that broke off. | The answer of the vendor, or 502. Or a fallback model. |
| `timeout` | Nothing came for `upstream_read_timeout`, before the headers (504) or after them (`cut=upstream_idle`). | A fallback model, when the timeout was before the headers. |
| `cancelled` | The client left during the hop, or took none of its answer for `upstream_read_timeout` (`cut=client_left`). Or the client left before any hop and its cancel failed a store read. | Nothing. |
| `caller_fault` | The upstream refused the request itself: a 400/409/413/415/422 with an error body. | The answer of the vendor, as sent. |
| `unknown` | A 4xx that carries nothing that pathway recognizes, such as an HTML 404 from a proxy between pathway and the vendor. | The answer of the vendor, as sent. |

### Timing groups

The access line shows where the time went in three groups: `latency`, `gateway` and `hop`. All values are in milliseconds. None of them reaches the client.

`latency` is the split of the total time:

| Field | Meaning |
|---|---|
| `total_ms` | The total: `gateway_ms` + `upstream_ms`. |
| `ttfb_ms` | The time to the first byte of the client. `ttft` is the same value in seconds. |
| `vendor_ms` | The hop by the clock of the vendor itself (`openai-processing-ms`). `-` from a vendor that sends none. |

`gateway` is the share of pathway, by stage:

| Field | Meaning |
|---|---|
| `auth`, `quota`, `body`, `transform`, `upstreamauth` | The time of that stage. |
| `ingressauth`, `pick` | The time of that stage, on an ingress. |
| `route` | The time of `route`, with its capacity wait included. |
| `fallback`, `retry` | The time of the stage, with the attempts that it discarded. Each of those attempts has an attempt line. |
| `respond` | The time of pathway between the first body byte of the upstream and the first byte of the client. |
| `other` | Every stage and gap that has no name here. |

The named phases and `other` sum to `gateway_ms`. A stage that the request never reached is absent.

`hop` is the hop as `net/http` traced it:

| Field | Meaning |
|---|---|
| `reused` | The connection came from the pool. |
| `connect`, `tls` | The dial and the TLS handshake. 0 when the connection came from the pool. |
| `send` | The request of pathway going out. |
| `wait` | The silence of the upstream before the first byte of its body. The headers of a vendor can come well before its first token, and that thinking time belongs to the vendor. |
| `stream` | The time from that byte to the last byte. |
| `chunks` | The body reads that brought bytes: one per upstream flush. That is about one per event on a stream, and a few on a unary answer. |
| `gap_max` | The longest silence between two of those reads, in ms. |

When pathway dialled nothing, the `hop` group is absent and `latency.upstream_ms` is 0. A line that ran no stage and dialled nothing carries none of the three groups. Examples are a health probe and an admin call.

To find a stalled stream, read `gap_max`:

- A stream that stalled for less than the read timeout shows `gap_max` near `stream`, with few `chunks`.
- A stream that the timeout cut shows `gap_max` at about the timeout, with `cut=upstream_idle`.

### Caller tags

A caller tags its own requests with the `X-Grove-Metadata` header:

- The request carries `X-Grove-Metadata: app=hrms, trace=7f3a-91`.
- The access line then shows `meta: {"app": "hrms", "trace": "7f3a-91"}`.

The tags show which app spent a key that several apps share. They can also carry the correlation id of the caller.

The limits are:

- A maximum of 16 pairs in 2 KB.
- A key has 1-32 characters of `a-z 0-9 _ . -`.
- A value has 1-128 printable ASCII characters, without a comma.
- A repeated key keeps its last value.
- Anything else is a 400 before the request goes further.

pathway logs the tags. It never counts them and never sends them upstream. The tags do not pin routing. `X-Grove-Session` does that.

### Attempt lines

The access line describes the last attempt only. Each attempt before it leaves its own line in the same log, with `msg="attempt"` and the same `rid`. The client never saw such an attempt, because `retry` or `fallback` held its answer and moved the request on.

| Field | Meaning |
|---|---|
| `attempt` | The number of the dial that failed, from 1. `0` for a model that `route` could not place, so pathway dialled nothing. |
| `model` | The model that this attempt was on. |
| `upstream`, `deployment`, `engine`, `served_model`, `upstream_rid`, `upstream_status`, `upstream_attempts`, `retry_after`, `remaining_requests`, `remaining_tokens`, `cut`, `failure_class` | As on the access line, for this attempt. |
| `reason` | As on the access line, for this attempt. See [The `reason` field of an attempt](#the-reason-field-of-an-attempt). |
| `upstream_key` | The id of the vendor credential that pathway dialled with. `-` on an engine. |
| `latency`, `gateway`, `hop` | As on the access line, for this attempt, from when it began. `ttfb_ms` and `respond` are absent, because the client never received this answer. |
| `rt` | The seconds that this attempt took. |
| `moved`, `to` | What the request moved to: `key` and the id of the next credential, or `model` and the fallback. |

A request that dialled three times leaves two `attempt` lines and one `access` line.

#### The `reason` field of an attempt

- When pathway dialled nothing, `reason` is the refusal of the pick.
- When the dial gave no status, `reason` is `upstream unavailable` or `upstream timed out`.

#### Skipped fallbacks

If pathway passes over a fallback without a dial, the process log shows `fallback skipped`. The causes are:

- The fallback is not granted.
- The fallback has no route on this surface.
- The fallback takes less than the request carries.

## Add a middleware

A new middleware needs one file in `transport/http/middleware/`, one `Register`, and one name in the chain.

1. Add one file in `transport/http/middleware/`.
2. In that file, register the middleware with `Register`, as in the example.
3. Add its name to `middleware` in `config.json`.
4. Send SIGUSR1.

```go
func init() { Register("guardrails", newGuardrails) }

func newGuardrails(deps Deps) (Middleware, error) {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			state := From(r)          // Identity, Model, Body, Decision — whatever ran above
			if bad(state.Body) {
				deny(w, r, domain.Deny(http.StatusForbidden, "blocked by policy"))
				return
			}
			next.ServeHTTP(w, r)
		})
	}, nil
}
```

Nothing else changes. If a name is not registered, pathway refuses it and keeps the running chain.

If the middleware needs something that is not on `Deps`, add it to `Deps`. Also ask whether that thing belongs on the request path at all.

## Offload a decision to another service

To offload a decision, write a middleware. Do not add a new abstraction. For example, put `offload("route")` above `route`:

1. `offload("route")` sends the decision inputs in a POST, under a deadline.
2. On a 200, it puts the answer in the request state, and `route` does nothing.
3. On a timeout or an error, it logs and lets the request go on to `route`.

Thus the fallback is the order of the chain.

If you build this, keep one rule: the remote service decides, and pathway always claims the slot. Without this rule, a remote service that is slow but alive can answer after pathway stopped the wait. That answer then claims a slot that nothing releases, and that engine leaves rotation permanently.

## Constraints

- All code that claims an in-flight slot must release it. `meter` releases the slot in a `defer` for this reason. Keep one owner for that counter, always.
