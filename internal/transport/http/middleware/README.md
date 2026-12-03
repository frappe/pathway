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
| [`drain`](#drain) | Refuses new requests with 503 while pathway shuts down or is in maintenance. Counts the requests that it lets through. |
| [`auth`](#auth) | Resolves the bearer to a key, its team and its groups, once. |
| [`quota`](#quota) | Checks the geography pin and the credit of the key. |
| [`body`](#body) | Reads the body within limits, and takes `model` and the session hint from it. |
| [`modelaccess`](#modelaccess) | Checks that the key can use the model, then counts the rate limits on the model. |
| [`payloadlog`](#payloadlog) | Logs the prompt and the output of a key that has `log_payloads` on. |
| [`route`](#route) | Selects an upstream and claims an in-flight slot on it. |
| [`meter`](#meter) | Releases the slot, and records the usage and the outcome of the hop, in a `defer`. |
| [`fallback`](#fallback) | Runs the stages below it again on the next model in `fallbacks`. |
| [`retry`](#retry) | Runs the stages below it again with a different vendor credential. |
| [`transform`](#transform) | Applies the registered body rewrites. |
| [`upstreamauth`](#upstreamauth) | Sets the forwarding headers and the auth of the target. |

### Order rules

The order is the behavior. These rules hold:

- `recover` is the first stage, so that it answers a panic in any stage below it.
- `accesslog` is above every stage that it times.
- `drain` is above `auth`. Thus a gateway that restarts gives the same answer whether the key of the caller is good or not.
- `meter` is directly below `route`, because `route` claims a slot and every stage below it must give that slot back.
- `fallback` and `retry` are below `meter`. Thus pathway bills a request one time, however many attempts it took.
- `fallback` and `retry` are above `transform` and `upstreamauth`. Thus each attempt rewrites the body and sets the credential again.
- `fallback` is above `retry`. Thus pathway tries every credential of a model before it tries the next model.

### Ingress chain

The ingress chain uses the same mechanism. It is `IngressChain` in `middleware.go`. It has six entries. [`ingressauth`](#ingressauth) and [`pick`](#pick) take the place of the gateway stages from `auth` to `transform`.

```
recover → accesslog → drain → ingressauth → pick → upstreamauth
```

### Other chains

- If `middleware` in `config.json` is a list with entries, that list replaces the built-in chain of the mode. See [Add a middleware](#add-a-middleware).
- The binary registers all 16 stages in both modes. Only the built-in chain keeps the tenant stages off an ingress.
- The server wraps the handler of each listener in `recover` and `accesslog`. Thus a health check, an admin call and a 404 each leave an access line. The `accesslog` of the chain then does nothing, because the request already has a state.
- The model lists, `/v1/key/balance` and the banner at `/` pass a chain of `drain` only.

## Stages

The request state is the `State` struct in `state.go`. `accesslog` creates it, and each stage gets it with `From(r)`. Names such as `Identity` and `Decision` below are fields of `State`.

Each stage has the same three items:

- Reads: the inputs of the stage.
- Writes: the fields of the request state that the stage sets.
- Refuses: when the stage ends the request, and with which status.

A refusal has the message in backticks below. For the form of the body, see [respond](../../respond/README.md). A stage that refuses also sets `Denied` and `DeniedReason`. The access line shows `DeniedReason` as `reason`.

### `recover`

`recover` turns a panic into a 500, so that no stage below it can drop a connection.

- Reads: nothing.
- Writes: nothing. It writes the line `panic serving request` to the process log.
- Refuses: 500 `gateway error` after a panic in a stage below it.

`recover` passes one panic on: `http.ErrAbortHandler`. `net/http` uses it when a client leaves in the middle of a response, and it is not a failure of pathway.

### `accesslog`

`accesslog` creates the request id, times the request, and writes the one durable line per request. See [Correlation](#correlation).

- Reads: the `X-Grove-Metadata` header.
- Writes: it creates the request state, and sets `RequestID`, `Started` and `Meta`. It sets `X-Request-Id` on the response.
- Refuses: 400 `X-Grove-Metadata: <reason>` if the header is not valid. See [Caller tags](#caller-tags).

### `drain`

`drain` refuses new requests while pathway shuts down or is in maintenance.

- Reads: the drain flag and the maintenance setting of the process.
- Writes: nothing in the request state. It adds each request that passes the drain flag to the in-flight count of the process. It removes the request from the count when the request ends. `GET /grove-admin/in-flight` returns that count.
- Refuses:
  - 503 `gateway is restarting, retry shortly` with `Retry-After: 5` while pathway shuts down. The error type is `draining`.
  - 503 `gateway is under maintenance, retry shortly` with `Retry-After: 30` while pathway is in maintenance. The error type is `maintenance`.

Each of these refusals also sets `Connection: close`. The `reason` on the access line is the error type, not the message.

### `auth`

`auth` resolves the caller once: the bearer, then the key, then the team and the groups.

- Reads: the `Authorization` header. If it is blank, the `x-api-key` header. A value without the `Bearer` scheme is the key itself.
- Writes: `Identity`.
- Refuses:
  - 401 `missing api key`
  - 401 `unknown api key`
  - 503 `key store error` or `group store error` if the store is unreadable

`auth` does not read the status of the key. `modelaccess` refuses a key that is not `active`.

### `quota`

`quota` checks the geography pin and the credit of the key.

- Reads: `Identity`, and the geography of the gateway (`GROVE_GATEWAY_GEOGRAPHY`).
- Writes: nothing.
- Refuses:
  - 403 `this key is restricted to geography <geography of the key>` if the key is pinned to a different geography. A gateway with no geography refuses every pinned key.
  - 402 if the `limited` flag of the team is set, or if the spend of the key is at or above its budget. The message is `key credits exhausted`. If the team has a cap message and its `limited` flag is not set, the message is the cap message.

Grove sets `limited` for a team that it suspended. `quota` runs before the status check of `modelaccess`. Thus a key that is not `active` and is also exhausted gets the 402.

### `body`

`body` does a bounded read and a JSON decode of the body, or a streaming parse of a form. It takes `model` and the session hint from the body.

- Reads: a JSON body, a form (see [Multipart bodies](#multipart-bodies)), or the query of an upgrade (see [Realtime sessions](#realtime-sessions)). It also reads the `X-Grove-Session` header, which overrides the `user` field of the body as the session hint.
- Writes: `Model` and `Session`. For a JSON body, also `Body`, `Raw` and `Fallbacks`. For a form, also `Form`.
- Refuses:
  - 400 `request body is not a JSON object`
  - 400 `request names no model` if there is no `model` in the body, in the form, or in the query of an upgrade.
  - 400 `fallbacks must be a list of at most 3 model names`. A blank name in the list is also refused.
  - 400 `could not read request body` if the read fails for a different reason.
  - 413 `request body too large` if the body is larger than `max_body_bytes`.
  - 408 `request body not received in time` if the body is not all here within 60 seconds. See [Body read deadline](#body-read-deadline).

If the body has `fallbacks`, `body` removes that field from the body that goes to the upstream.

### `modelaccess`

`modelaccess` calls `domain.Evaluate` for the key and the model. Then it counts the rate limits on the model.

- Reads: `Identity`, `Model` and `Fallbacks`.
- Writes: `OverLimit`, when it holds a 429.
- Refuses:
  - 401 `key revoked or inactive` if the status of the key is not `active`.
  - 402 if the key is exhausted. In the built-in chain, `quota` refuses this case first.
  - 403 `access not allowed for model <model>` if `CanUse` is false.
  - 429 `rate limit exceeded: <value> <requests|tokens> per <window>[ on <model>] (<team|key>)` with `Retry-After` if the request is over a rate limit.
  - 503 `limit store error` if the store is unreadable.

If the body names any `fallbacks`, `modelaccess` holds the 429. `route` then asks the models in `fallbacks` first. For the limits, see [Rate limiting](../../../service/admission/README.md#rate-limiting).

### `payloadlog`

`payloadlog` logs the prompt as the client sent it and the output as the client received it. It writes one line per request to `GROVE_PAYLOAD_LOG`. It runs only if that file is set, `log_payloads` of the key is on, and the request has a JSON body or a form. See [Payload log](#payload-log).

- Reads: `Identity`, `Raw`, `Form`, and the response as it passes.
- Writes: nothing.
- Refuses: never.

### `route`

`route` selects an upstream for the model. For an engine or an ingress, it selects by surface, sticky session, region, capacity and least in-flight. It waits up to `capacity_wait` for room. Then it claims an in-flight slot. For a vendor row, it selects by surface and region, and claims no slot. See [Route selection](../../../service/routing/README.md#route-selection).

- Reads: `Identity`, `Model`, `Session`, `Body`, `OverLimit` and `Fallbacks`.
- Writes: `Decision`, and `Fallback` when a fallback model takes the request. It sets `X-Request-Id` on the request to the upstream to the request id.
- Refuses:
  - 429 `every replica of <model> is at capacity` after the wait.
  - 503 `no healthy server for model` if the model has no healthy route.
  - 503 `model unavailable` if the store is unreadable, or if no route of the model has a pricing with an `id` and a `counters` table.
  - 404 `<model> does not serve <path>` if no route of the model serves the path on this surface.
  - 400 `<model> does not run <tool>` if every route of the model denies a tool that the request names.
  - The 429 that `modelaccess` held, if no fallback takes the request.

If the refusal is a 429 or a 503, and the client is still there, `route` asks the models in `fallbacks` first. A 404 or a 400 goes to the client at once. `route` does not check the inputs of the model that the client asked for. It checks them only for a fallback. See [Skipped fallbacks](#skipped-fallbacks).

### `meter`

`meter` releases the in-flight slot, and records the usage and the outcome of the hop. It does this in a `defer`, so it runs on a disconnect, a panic and a dead upstream alike.

- Reads: `Identity`, `Decision` and `Outcome`.
- Writes: nothing.
- Refuses: never.

### `fallback`

`fallback` runs the stages below it again on the next model in the `fallbacks` of the body. It does nothing if the body names no `fallbacks`. It decides when the status of an attempt arrives, before any byte goes to the client. It moves to the next model only if the client is still there and one of these is true:

- The failure class of the attempt is one that `domain.MovesModel` accepts: `rate_limit`, `credential`, `quota`, `model_access`, `region_blocked`, `model_gone`, `transient` or `timeout`.
- The attempt was already on a fallback model, and its status is 400 or higher.

See [Fallback models](../../../service/routing/README.md#fallback-models).

- Reads: `Fallbacks`, `Raw` and `Outcome`.
- Writes: `Fallback` and `Decision`. It also sets `X-Grove-Fallback` on the response.
- Refuses: never. If no model is left, the client gets the last answer.

Before the next attempt, `fallback` does these steps for the attempt that lost:

1. It writes an [attempt line](#attempt-lines).
2. It releases the in-flight slot, unless the next upstream is the same one.
3. It records the outcome of the hop for the health count. It records no usage.

### `retry`

`retry` runs the stages below it again with the next credential of the route. It does this when the failure class of the answer is the fault of the credential (`domain.Rotates`):

- `rate_limit`
- `credential`
- `quota`
- `model_access`
- `region_blocked`

`retry` runs again only if all of these are true:

- The route has more than one credential.
- The request has a JSON body and is not an upgrade.
- The client is still there.
- The ring of the route has a credential left. A class other than `rate_limit` retires the credential for the rest of the request. A `rate_limit` sets the credential aside. When no other credential is left, `retry` tries the credentials that were set aside one more time.

To find the class of a 4xx from a vendor, `retry` holds up to 64 KiB of the body and reads it. It does not read the body of an answer from an engine or an ingress.

- Reads: `Decision`, `Raw` and `Outcome`.
- Writes: the credential in `Decision`, and the class in `Outcome`.
- Refuses: 502 `upstream unavailable` in place of the answer of the upstream, if the class of the last attempt is `credential` or `quota`. This applies to a route with one credential also, and to an engine. See [Failure classes](#failure-classes).

`retry` also does these things for each attempt:

- It counts the attempt against its credential (`pk:<key id>`). It does not count an attempt that the client left before any status.
- It writes the line `upstream failed` to the process log when the upstream gave a status and the class is a fault of the upstream. The line has up to 512 bytes of the body.

### `transform`

`transform` applies the registered body rewrites. It encodes the body again only if a rewrite changed something. On an upgrade, it writes the model id of the upstream into the `model` query parameter.

- Reads: `Body`, `Identity` and `Decision`.
- Writes: `Body`. For each attempt, it also sets `X-Grove-Changed` on the response to the changes that the rewrites report. It removes the header if they report none. A rewrite reports only a change that alters what the model does, so a rename is not in the header. See [Headers](../README.md#headers).
- Refuses: 500 `gateway error` if a rewrite fails.

### `upstreamauth`

`upstreamauth` prepares the headers of the request for the hop.

- Reads: `Decision`.
- Writes: nothing. It changes only the headers of the request.
- Refuses: never.

It does these steps:

1. It removes `Authorization`, `x-api-key`, `X-Grove-Metadata`, `X-Grove-Session`, `X-Grove-Model` and `X-Grove-Session-Key`.
2. It sets `X-Forwarded-For` and `X-Real-IP` to the address of the client. It overwrites a value that the client sent.
3. It sets the auth of the target:
   - For an engine or an ingress (`engineAuth`): `Authorization: Bearer <credential>`, if the route has a credential.
   - For an ingress, also `X-Grove-Model` and `X-Grove-Session-Key`.
   - For a vendor (`vendorAuth`): it removes `X-Request-Id` and sets the extra headers of the route. Then it sets the auth headers of the vendor type for the dialect of the route.

### `ingressauth`

`ingressauth` is in the ingress chain. It makes sure that the caller is a gateway.

- Reads: the bearer in `Authorization`, and `GROVE_INGRESS_TOKEN`.
- Writes: nothing.
- Refuses: 401 `not-a-gateway` if the bearer is not the token. If the token is blank, it refuses every request.

### `pick`

`pick` is in the ingress chain. It selects a replica of the model by sticky session, capacity and least in-flight, and claims an in-flight slot. It releases the slot in a `defer`. It reads no body, does not wait for room, and does not read the failure counts.

- Reads: the headers `X-Request-Id`, `X-Grove-Model` and `X-Grove-Session-Key`.
- Writes: `RequestID` (the id of the gateway replaces the id that the ingress created), `Model` and `Decision`. It sets `X-Grove-Engine` on the response to the deployment of the replica, or `-`. If the request has a session key, it pins the key to the replica for 30 minutes.
- Refuses:
  - 400 `no-model` if `X-Grove-Model` is blank.
  - 503 `no-replica` if the store of the ingress has no healthy route for the model, or the store is unreadable.
  - 429 `at-capacity` if every replica is at capacity.

A refusal of `ingressauth` or `pick` has the reason in the `X-Grove-Reason` header and this body:

```json
{"error": {"message": "no-replica", "type": "grove_ingress"}}
```

## Multipart bodies

`model` decides routing and access. On an endpoint that carries a file, such as `/v1/audio/transcriptions`, `model` arrives as a form field and not as a JSON key.

`body` branches on the content type, not on the path. A request with a `multipart/*` content type and a boundary is a form. For a form, `body` does these steps:

1. It reads the form through a tee, part by part, and stops at the `model` field.
2. It reads each form value up to 4 KiB. For each file part, it keeps only the stand-in `[file <name> <content type>]`.
3. It hands the request on as the exact bytes that the client sent: the same boundary, the same order of the parts, the same encoding.

These rules apply:

- `body` takes the session hint from the `user` field only if that field comes before `model`.
- If the form has no `model` field, `body` reads the whole form and then refuses with 400 `request names no model`.
- pathway never encodes a form again. A form never becomes a `transform.Body`, so the `transform` stage skips it and does not try to serialize a form as JSON.
- `retry` and `fallback` cannot send a form again, because pathway does not keep its bytes.

### Memory use

A threshold bounds the memory, not the size of the file.

- If the client sends `model` before its file, pathway captures almost nothing.
- If the client sends `model` last, pathway must capture everything before it. The capture goes to memory up to 1 MiB, and to a temporary file above that. This is the split of `client_body_buffer_size` in nginx, for the same reason.

The temporary file:

- pathway creates the file in `os.TempDir()` and unlinks it immediately. The descriptor is then the only handle. The space returns when the request ends, also if the process dies first.
- To move the file, set `TMPDIR` on the unit.
- If pathway cannot create the file, it writes a warning to the process log one time for the request and keeps the capture in memory. `max_body_bytes` still bounds that memory.
- If a write to the file fails, the request gets a 400 `could not read request body`.

### Size limit

`max_body_bytes` is the limit. Its default is 32 MiB.

- If a form announces a `Content-Length` larger than the limit, pathway refuses it with a 413 before it reads anything.
- A chunked form has no `Content-Length`, so pathway finds its size while it reads. If the form crosses the limit before `model`, the request gets a 413.
- If a chunked form crosses the limit after `model`, `route` already selected the upstream. The read of the body fails in the middle of the hop, and the request gets an error status.
- For a JSON body, pathway reads up to the limit and then refuses with a 413.

### Body read deadline

Only the bytes that `body` reads have a deadline. Every body that `body` reads must arrive within 60 seconds of the start of the `body` stage, or the request gets a 408. This applies to a whole JSON body, and to a form up to its `model`.

The reason is that header timeouts stop at the headers. Without this deadline, a client that sends its body very slowly holds a goroutine and up to `max_body_bytes` of buffer. It holds them for as long as it wants.

The rest of a form streams through `proxy` with no time limit, on purpose. A deadline there would fail inside the hop. A slow client would then look like a failed upstream and count against that upstream.

## Realtime sessions

A realtime session is a WebSocket upgrade. pathway treats a request as an upgrade when it has the header `Upgrade: websocket` and its `Connection` header has the token `upgrade`. An upgrade has no body. `body` takes the model from the query string, where the OpenAI realtime API puts it (`?model=…`). It takes the session hint from `?user=`, or from `X-Grove-Session`. `body` reads no body and restores none, because a `Content-Length` on an upgrade breaks the handshake before it reaches an engine.

The other stages apply with these differences:

- `route` lets each model on an engine or an ingress serve the path, because no output claims a path such as `/v1/realtime`. A vendor route serves only `/v1/chat/completions`, `/v1/embeddings` and `/v1/messages`, so an upgrade to a vendor model gets a 404.
- `transform` changes only the `model` query parameter, to the model id of the upstream when the route has one.
- `retry` and `fallback` do not send an upgrade again.
- `payloadlog` writes no line.

`ModifyResponse` skips the usage tee on a `101` on purpose. ReverseProxy needs that body to stay an `io.ReadWriteCloser`, so that it can write back to the engine. A wrapper around the body makes the handshake fail.

### Usage of a realtime session

pathway records the usage at disconnect, not at connect.

- `meter` is deferred. For a hijacked connection, the handler does not return until the session ends. Thus pathway does not bill an open session while it stays open.
- A session is one `request_count`, however long it ran.
- A session has no token counts. After the connection is hijacked, the usage tee sees no frame.

### In-flight slot of a realtime session

pathway releases the in-flight slot when the session ends. The store drops a slot that is older than 15 minutes when it counts the slots of the engine. Thus a session counts against the capacity of its engine for at most 15 minutes, however long it runs.

## Payload log

The payload log is the one place where pathway keeps customer content and not metadata. For this reason, two settings must both be on:

- The box has `GROVE_PAYLOAD_LOG`.
- The team of the key has `log_payloads`. Grove pushes it on the team record (`team:<team>`). `auth` copies it onto the key for each request, so a change takes effect on the next request. If the store has no record for the team, pathway reads the `log_payloads` field of the key record.

pathway writes one JSON line per request, when the request ends. A client that disconnected in the middle of a stream still gets a line, with the output that it received. A request with no JSON body and no form, such as a realtime session, gets no line.

### Fields of a payload line

The line starts with `time`, `level` and `msg` (`payload`). Then it has these fields, in this order: `rid`, `key`, `team`, `model`, `fallback`, `path`, `status`, `prompt`, `output`, `output_encoding`, `prompt_bytes`, `output_bytes`.

- `rid` joins the line to the access line.
- `key` is the prefix of the key.
- `fallback` is the model whose output this is, when that model is not the model that the client asked for. Otherwise it is `-`.
- `path` is the path after pathway removes the `/openai` or `/anthropic` base.
- `status` is the status that the client received.
- `output_encoding` is present only when it is `base64`.
- `prompt_bytes` is the size of the JSON body. For a form, see [Logged uploads](#logged-uploads).
- `output_bytes` is the size of the response body.

### Position in the chain

`payloadlog` is between `modelaccess` and `route`.

- A refusal by a stage above it leaves no line. These are 400, 401, 402, 403, 408 and 413, a 429 from a rate limit, and a 503 from `drain` or from an unreadable store.
- A 429 from a rate limit that `modelaccess` holds for the fallbacks is not a refusal there, so that request leaves a line.
- A refusal by `route` is below it, so it leaves a line. An example is a 400 for a denied tool.
- Every request that reaches `route` leaves a line, one per request, whatever `fallback` and `retry` did.

### Logged content

| Content | What the log keeps |
|---|---|
| Text | All of it, never truncated. See [Logged text](#logged-text). |
| Inline media | The item as sent, if its string is 256 KiB or less. A stand-in above that. See [Logged inline media](#logged-inline-media). |
| A file response | base64 up to 256 KiB. A stand-in above that. See [Logged file responses](#logged-file-responses). |
| An upload | Its form fields, with a stand-in for each file. See [Logged uploads](#logged-uploads). |
| A realtime session | No line. The request has no JSON body and no form. |
| A secret | Never the secret. Each one becomes `[SECRET:<format>]`. See [Secret redaction](#secret-redaction). |

### Logged text

- `prompt` is the body as the client sent it, before any transform.
- `output` is what the client received, after the model swap, with the error event included.
- pathway never truncates text.
- A stream is its raw `data:` frames, not text that pathway put together again.
- pathway replaces large inline media and secrets in both fields. See the subsections below.

### Logged inline media

pathway looks for inline media only in a body that is JSON. A string value is inline media in these two cases:

- It starts with `data:` and contains `;base64,`, under any key.
- It is under the key `data` or `b64_json`, it is 1 KiB or longer, and its first 1024 characters are base64 characters. The base64 keys cover OpenAI `input_audio`, `audio` and generated images, and Anthropic `source`.

A shorter value under `data` or `b64_json` is text, and pathway scans it for secrets.

pathway keeps an item as sent if its string is 256 KiB or less. A larger item becomes a stand-in such as `[media image/png 834512 bytes sha256:9f2c…]`. The stand-in holds these values:

- The type. It comes from the `data:` URI, or from the field `media_type` or `format` next to the value. Without those, it is `application/octet-stream`.
- The decoded size.
- The first 16 hex characters of the SHA-256 hash of the decoded bytes.

That is sufficient to match a file that the customer sends, and pathway does not keep the file. If the value does not decode as base64, the size and the hash are those of the string.

### Logged file responses

A file response has the type `audio/*`, `image/*`, `video/*` or `application/octet-stream`. Speech is an example.

- Up to 256 KiB, the log holds the file as base64, with `output_encoding: "base64"`.
- Above 256 KiB, the log holds a stand-in such as `[media audio/mpeg 2097152 bytes]`. The recorder stops holding the bytes when its copy is larger than the limit.

The client gets every byte in both cases.

### Logged uploads

An upload, such as a transcription, is logged as its form fields in a JSON object. Each file is a stand-in, such as `"file": "[file talk.mp3 audio/mpeg]"`, and never the file.

- pathway sees only the parts up to `model`, because the rest streams to the upstream unread.
- `prompt_bytes` is the `Content-Length` of the whole form. It is `-1` when the form is chunked.

### Secret redaction

pathway replaces each secret with `[SECRET:<label>]`. The label is the name of the format in the list `secretFormats` in `payloadsecrets.go`, for example `[SECRET:github-token]`. The list has 32 formats, in two groups:

- Formats from the Secrets guardrail of OpenRouter ([the list](https://openrouter.ai/docs/guides/features/guardrails/secret-formats)), under the labels of OpenRouter. They cover AWS, GitHub, GitLab, OpenAI, Anthropic, OpenRouter, Google, Stripe, Slack, npm, SendGrid and Hugging Face. They also cover Databricks, Atlassian, Doppler, Linear, Shopify, Telegram, age, JWTs, Bitcoin extended keys, Ethereum keys, PEM private keys, PyPI and DigitalOcean.
- The keys of Grove itself (`gr_…`), under the label `grove-api-key`.

Match rules:

- For most formats, a known prefix followed by at least 16 key characters is a match, whatever the length after that. The minimum of 16 keeps names such as `hf_token` intact.
- Seven formats have a shape of their own. See the table below.
- The list has no format for a Bitcoin WIF key. That key has no prefix, only a length and an alphabet that ordinary ids share.

| Label | Shape |
|---|---|
| `aws-access-key-id` | `AKIA`, `ASIA`, `ABIA`, `ACCA`, or `A3T` and one character. Then 12 or more uppercase letters or digits. |
| `openai-legacy-api-key` | `sk-` and 32 or more letters or digits. |
| `sendgrid-api-key` | `SG.` and two parts of 16 or more characters, with a dot between them. |
| `slack-webhook-url` | A `https://hooks.slack.com/` URL under `services`, `workflows` or `triggers`. |
| `json-web-token` | Two parts that each start with `eyJ` plus 8 or more characters, then a dot and an optional third part. |
| `ethereum-private-key` | `0x` and exactly 64 hex characters. |
| `private-key-block` | A `BEGIN … PRIVATE KEY` block up to its `END` line, or to the end of the text if the `END` line is missing. |

Where the redaction runs:

- It runs on every string value of a JSON prompt, a JSON output and the upload fields. It runs on the whole text of a body that is not JSON. In a stream, it runs on each `data:` line alone.
- It does not run inside inline media. A base64 image can hold runs that have the shape of a key, and redaction would corrupt the image.
- It does not run on a file response.

What the redaction gets wrong:

- It misses a secret that the model streams across several events.
- It misses anything without a known prefix, such as a password.
- It redacts some text that only has the shape of a secret. An Ethereum transaction hash looks like a private key. OpenRouter accepts the same error.

pathway logs a body with no secret and no large media byte for byte. It encodes a JSON body again if the body has a secret or large media. The body that it encodes again has the keys of each object in sorted order.

### Memory cost

pathway holds a text response in memory until it writes the line. Thus a long stream for a key with `log_payloads` on costs memory equal to its size.

## Correlation

Use this section to follow one request across the logs.

### Request id

Every request gets a `uuid v7` at the point where the access line starts. This includes a request that pathway admits or refuses, a health probe, and an admin call. The id is time-ordered and opaque. It is canonical, and it overrides any id that the client sent.

pathway answers the id as `X-Request-Id`. `route` sends it to an engine or an ingress under the same name:

- An ingress adopts the id of the gateway in place of its own (`pick`).
- vLLM adopts `X-Request-Id` as its own request id.

Thus one grep for the id finds the request in the gateway log, the ingress log and the engine log.

pathway does not send the id to a vendor. `upstreamauth` removes `X-Request-Id` from the hop to a vendor.

pathway does not set a `Request-Id` header. That is the name that the Anthropic SDK reads.

### Access line fields

The id does not show where the request went. The access line does. It is one JSON line with `msg` set to `access`. It goes to `GROVE_ACCESS_LOG`, or to the process log if that file is not set. After `time`, `level` and `msg`, the line has these fields, in this order:

| Field | Meaning |
|---|---|
| `remote` | The address of the peer. pathway does not read `X-Forwarded-For` for it. |
| `method`, `path` | The method and the full path of the request, with the `/openai` or `/anthropic` base. |
| `status`, `bytes` | The status and the number of body bytes that the client received. |
| `rt` | The total time of the request, in seconds. |
| `ttft` | The seconds to the first body byte of the client. Present only when pathway selected an upstream. |
| `attempts` | How many times pathway dialled an upstream for the request. See [`attempts` values](#attempts-values). |
| `key`, `team` | The prefix of the key, and its team. `-` when pathway resolved no key. |
| `model` | The model that the client asked for. |
| `fallback` | The model that served in its place. `-` when the model that the client asked for served. |
| `rid` | The request id. |
| `upstream` | The URL of the upstream that pathway selected. |
| `upstream_rid` | On a vendor row, the id of the vendor itself. It never reaches the client. |
| `deployment` | The deployment of the route that pathway selected. |
| `engine` | The deployment that an ingress selected, from its `X-Grove-Engine` header. |
| `served_model` | The id that the upstream answered under, when it is not the id that the client knows. See [`served_model` values](#served_model-values). |
| `upstream_status` | The status of the upstream. 0 when the hop gave none. |
| `upstream_attempts`, `retry_after`, `remaining_requests`, `remaining_tokens` | See [Vendor headers on the access line](#vendor-headers-on-the-access-line). |
| `reason` | The message of the refusal of pathway. Otherwise the reason of the hop: the `X-Grove-Reason` of an ingress, `upstream unavailable` or `upstream timed out`. |
| `cut` | How the request ended. See [`cut` values](#cut-values). |
| `failure_class` | What went wrong. See [Failure classes](#failure-classes). |
| `latency`, `gateway`, `hop` | Where the time went. See [Timing groups](#timing-groups). |
| `meta` | The tags of the caller. Present only when the request has tags. See [Caller tags](#caller-tags). |

A string field with no value is `-`. For the attempts before the last one, see [Attempt lines](#attempt-lines).

### `cut` values

`cut` is `-` for a response that finished. Otherwise it names who ended the response:

- `client_left`: the client is gone, or took nothing for the read timeout.
- `upstream_idle`: the upstream was silent for the read timeout.
- `upstream`: the body of the upstream broke off.

pathway cannot tell an upstream that ends a stream early but cleanly from an upstream that finished. That line reads `-`.

### `attempts` values

- 0: pathway dialled nothing. It refused the request, or answered it itself.
- 1: pathway dialled one upstream.
- More than 1: `retry` moved the request to a different credential, or `fallback` moved it to a different model.

### `served_model` values

`served_model` is the id that the upstream answered under, when that id is not the one by which the client knows the serving model. Examples are a dated snapshot, or the spelling that a vendor uses for an alias. pathway reads the id from the `model` field of the line or the body that carries the usage. The field is `-` when the two ids are the same, or when the answer named none.

### Vendor headers on the access line

The access line also holds what the vendor said about the hop in its own headers. No other place shows this. `proxy` removes every upstream header that a client has no use for before the response goes on.

| Field | Meaning |
|---|---|
| `upstream_attempts` | How many times Baseten ran the request on its side (`X-Baseten-Model-Prediction-Attempts`). A value above 1 shows where a slow response spent its time. |
| `retry_after` | On a status of 400 or higher, the `Retry-After` of the vendor. |
| `remaining_requests`, `remaining_tokens` | On a status of 400 or higher, the headroom that the vendor reports (`x-ratelimit-remaining-*`, `anthropic-ratelimit-*-remaining`). |
| `upstream_rid` | The `X-Request-Id` or `Request-Id` of the vendor. For Baseten, `X-Baseten-Request-Id` if those are blank. |

`latency.vendor_ms` also comes from a header of the vendor. See [Timing groups](#timing-groups).

These fields are `0` or `-` for an engine or an ingress, and for a vendor that sends none.

### Failure classes

`failure_class` names what went wrong. There is one name per cause, whichever vendor said it (`domain.FailureClass`). It is `-` when nothing went wrong.

pathway reads the class from the status and the error body when `retry` read that body. `retry` reads the body only for a 4xx of a vendor row. For every other answer, pathway reads the class from the status alone. The reason for the body is that vendors disagree on which status carries which fact.

The table shows the causes in the order in which `domain.FailureClass` tests them. The words in quotes are examples of the phrases that it looks for in the body. The full lists are in `internal/domain/route.go`.

| `failure_class` | Cause | Result |
|---|---|---|
| `quota` | The account is out of credit or over a cap: a 402, `insufficient_quota`, "credit balance", or "spend limit". | The next credential. If none is left: 502 `upstream unavailable`, or a fallback model. |
| `rate_limit` | A 429, or rate-limit wording in a 4xx other than 401 and 403. | The next credential. See [`retry`](#retry). If none is left: the answer of the vendor, or a fallback model. |
| `transient` | The upstream broke: a 5xx, a connection refused or reset, or a body that broke off. | The answer of the upstream, or 502 `upstream unavailable` when it gave no status. Or a fallback model. |
| `region_blocked` | The vendor refuses the location of the request: `unsupported_country_region_territory`, or "location is not supported". | The next credential. If none is left: the answer of the vendor, or a fallback model. |
| `credential` | The upstream rejected the credential: a 401, `invalid_api_key`, `authentication_error`, "API key not valid", or a 403 that is not about a model. | The next credential. If none is left: 502 `upstream unavailable`, or a fallback model. |
| `model_gone` | The vendor retired the model: a 410, or a body that names the model with "deprecated" or `model_decommissioned`. | The answer of the vendor, or a fallback model. |
| `model_access` | This credential cannot reach the model: `model_not_found`, a 404 that names a model, or a `not_found_error` or `permission_error` that names a model. | The next credential. If none is left: the answer of the vendor, or a fallback model. |
| `caller_fault` | The vendor refused the request itself: a 400, 409, 413, 415 or 422 with an error body. | The answer of the vendor, as sent. |
| `unknown` | A 4xx that carries nothing that pathway recognizes, such as an HTML 404 from a proxy between pathway and the vendor. | The answer of the upstream, as sent. |
| `timeout` | The dial timed out, or nothing came for `upstream_read_timeout`, before the headers (504) or after them (`cut=upstream_idle`). | 504 `upstream timed out` before the headers, or a fallback model. No fallback after the headers. |
| `cancelled` | The client left during the hop, or took none of its answer for `upstream_read_timeout` (`cut=client_left`). Or the client left before any hop and its cancel failed a store read. | Nothing. |

These rules also apply:

- A hop that did not finish gets its class from `cut`, whatever its status was: `client_left` gives `cancelled`, `upstream_idle` gives `timeout`, and `upstream` gives `transient`.
- An engine or an ingress never gets `caller_fault`, because pathway does not read its body. Its 400 or 404 is `unknown`.
- A fallback model takes the request only if the body names `fallbacks` and the answer did not start. See [`fallback`](#fallback).

### Timing groups

The access line shows where the time went in three groups: `latency`, `gateway` and `hop`. All values are in milliseconds. None of them reaches the client.

`latency` is the split of the total time:

| Field | Meaning |
|---|---|
| `total_ms` | The total: `gateway_ms` + `upstream_ms`. |
| `upstream_ms` | The time of the hop, from the dial to its end, without `respond`. |
| `gateway_ms` | The total without `upstream_ms`. |
| `ttfb_ms` | The time to the first body byte of the client. Absent when the client received no body byte. `ttft` is the same value in seconds. |
| `vendor_ms` | The hop by the clock of the vendor itself (`openai-processing-ms`). `-` from a vendor that sends none. |

`gateway` is the share of pathway, by stage:

| Field | Meaning |
|---|---|
| `auth`, `quota`, `body`, `transform`, `upstreamauth` | The time of that stage. |
| `ingressauth`, `pick` | The time of that stage, on an ingress. |
| `route` | The time of `route`, with its capacity wait included. |
| `fallback`, `retry` | The time of the stage, with the attempts that it discarded. Each of those attempts has an attempt line. |
| `respond` | The time of pathway between the first body byte of the upstream and the first body byte of the client. Absent when either byte is missing. |
| `other` | Every stage and gap that has no name here. |

The named phases and `other` sum to `gateway_ms`. A stage that the request never reached is absent. The stages `drain`, `modelaccess`, `payloadlog` and `meter` have no name here, so their time is in `other`.

`hop` is the hop as `net/http` traced it:

| Field | Meaning |
|---|---|
| `reused` | The connection came from the pool. |
| `connect`, `tls` | The dial and the TLS handshake. 0 when the connection came from the pool. |
| `send` | The request of pathway going out. |
| `wait` | The time from the end of the send to the first byte of the body of the upstream. The headers of a vendor can come well before its first token, and that time belongs to the vendor. |
| `stream` | The time from that byte to the last byte. |
| `chunks` | The body reads that brought bytes: one per upstream flush. That is about one per event on a stream, and a few on a unary answer. |
| `gap_max` | The longest silence between two of those reads, in ms. |

When pathway dialled nothing, the `hop` group is absent and `latency.upstream_ms` is 0. A line that ran no stage of a chain and dialled nothing carries none of the three groups. Examples are a health probe and an admin call.

To find a stalled stream, read `gap_max`:

- A stream that stalled for less than the read timeout shows `gap_max` near `stream`, with few `chunks`.
- A stream that the timeout cut shows `gap_max` at about the timeout, with `cut=upstream_idle`.

### Caller tags

A caller tags its own requests with the `X-Grove-Metadata` header:

- The request carries `X-Grove-Metadata: app=hrms, trace=7f3a-91`.
- The access line then shows `meta: {"app": "hrms", "trace": "7f3a-91"}`.

The tags show which app spent a key that several apps share. They can also carry the correlation id of the caller.

The limits are:

- A maximum of 16 pairs in 2048 bytes. A comma separates the pairs.
- A pair is `key=value`. pathway removes the spaces around the key and around the value.
- A key has 1-32 characters of `a-z 0-9 _ . -`.
- A value has 1-128 printable ASCII characters, without a comma.
- A repeated key keeps its last value.
- Anything else is a 400 `X-Grove-Metadata: <reason>` before the request goes further.

pathway logs the tags. It never counts them and never sends them upstream. The tags do not pin routing. `X-Grove-Session` does that.

### Attempt lines

The access line describes the last attempt only. Each attempt before it leaves its own line in the same log, with `msg="attempt"` and the same `rid`. The client never saw such an attempt, because `retry`, `fallback` or `route` held its answer and moved the request on.

| Field | Meaning |
|---|---|
| `attempt` | The number of the dial that failed, from 1. `0` for a model that `route` could not place, so pathway dialled nothing. |
| `model` | The model that this attempt was on. |
| `upstream`, `deployment`, `engine`, `served_model`, `upstream_rid`, `upstream_status`, `upstream_attempts`, `retry_after`, `remaining_requests`, `remaining_tokens`, `cut`, `failure_class` | As on the access line, for this attempt. |
| `reason` | As on the access line, for this attempt. See [The `reason` field of an attempt](#the-reason-field-of-an-attempt). |
| `upstream_key` | The id of the vendor credential that pathway dialled with. `-` on an engine. |
| `latency`, `gateway`, `hop` | As on the access line, for this attempt, from when it began. `ttfb_ms` and `respond` are absent, because the client never received this answer. See the note below. |
| `rt` | The seconds that this attempt took. |
| `moved`, `to` | What the request moved to: `key` and the id of the next credential, or `model` and the fallback. |

A request that dialled three times leaves two `attempt` lines and one `access` line.

On an attempt line, the `gateway` group also has the time of each stage that the request reached before the attempt began. Thus its phases do not sum to `gateway_ms`.

#### The `reason` field of an attempt

- When pathway dialled nothing, `reason` is the refusal of the pick, or the 429 that `modelaccess` held.
- When the dial gave no status, `reason` is `upstream unavailable` or `upstream timed out`.
- When an ingress refused the hop, `reason` is its `X-Grove-Reason`.
- Otherwise `reason` is blank.

#### Skipped fallbacks

If pathway passes over a fallback without a dial, the process log shows `fallback skipped` at level `info`, with `rid`, `model` and `err`. The cause is a refusal by one of the checks on the fallback, in this order:

1. `Authorize`: the key is not active, is exhausted, or does not have access to the fallback.
2. The rate limits of the team on the fallback. If `modelaccess` held a 429 for the model that the client asked for, this check also counts the limits of the key.
3. The pick. It refuses a fallback in these cases:
   - The fallback has no healthy route, or is at capacity.
   - The fallback does not serve this path on this surface.
   - The fallback does not take an input that the request carries (an image or a file).
   - The fallback denies a tool that the request names.

## Add a middleware

A new middleware needs one file in `transport/http/middleware/`, one `Register`, and one name in the chain.

1. Add one file in `transport/http/middleware/`.
2. In that file, register the middleware with `Register`, as in the example.
3. Add its name to the chain. Use one of these two ways:
   - Add the name to `GatewayChain` or `IngressChain` in `middleware.go`.
   - Set `middleware` in `config.json` to the full list of stages, with the new name at its position. This list replaces the built-in chain, so it must hold every stage that must run.
4. Build the binary and deploy it. The registry is part of the binary.
5. If you changed `config.json` on a pathway that already runs the new binary, send SIGUSR1.

The `config.json` template of Grove does not write `middleware`. A play of Grove that writes `config.json` removes the key.

```go
func init() { Register("guardrails", newGuardrails) }

func newGuardrails(deps Deps) (Middleware, error) {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			state := From(r)          // Identity, Model, Body, Decision: whatever ran above
			if bad(state.Body) {
				deny(w, r, domain.Deny(http.StatusForbidden, "blocked by policy"))
				return
			}
			next.ServeHTTP(w, r)
		})
	}, nil
}
```

Nothing else changes. If a name in `middleware` is not registered, the result depends on the time:

- At startup, pathway does not start. The error is `unknown middleware "<name>"; registered: [...]`.
- At a reload, pathway refuses the new list, writes an error to the process log, and keeps the running chain.

If the middleware needs something that is not on `Deps`, add it to `Deps`. Also ask whether that thing belongs on the request path at all.

## Offload a decision to another service

To offload a decision, write a middleware. Do not add a new abstraction. For example, put `offload("route")` above `route`:

1. `offload("route")` sends the decision inputs in a POST, under a deadline.
2. On a 200, it puts the answer in the request state, and `route` does nothing.
3. On a timeout or an error, it logs and lets the request go on to `route`.

Thus the fallback is the order of the chain.

The binary has no `offload` stage. If you build this, keep one rule: the remote service decides, and pathway always claims the slot. Without this rule, a remote service that is slow but alive can answer after pathway stopped the wait. That answer then claims a slot that nothing releases. The slot counts against the engine until the store drops it after 15 minutes.

## Constraints

- All code that claims an in-flight slot must release it. `meter` releases the slot in a `defer` for this reason. Keep one owner for that counter, always.
- Two other stages release a slot: `fallback` releases the slot of the attempt that lost, and `pick` releases its own slot on an ingress.
