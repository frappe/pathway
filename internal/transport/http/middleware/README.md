# The request path

The chain, top to bottom. The diagram is in the [root README](../../../../README.md#the-request-path);
the order is `GatewayChain` in `middleware.go`.

| Stage | Does |
|---|---|
| `recover` | panic → 500, so nothing below can drop a connection |
| `accesslog` | mints the request id, times the request, writes the one durable line per request |
| `drain` | while shutting down: 503 + `Retry-After` + "gateway is restarting" |
| `auth` | bearer → key → groups, once, into the request state |
| `quota` | the geography pin → 403; the peer's address outside the team's `allowed_ips` → 403; the credit flag the control plane pushed, or the key's cap spent → 402 |
| `body` | bounded read + JSON decode, or a streaming form parse; `model` and the session hint come out here. Not a JSON object, or no `model` in it (or in the form, or an upgrade's query) → 400; over `max_body_bytes` → 413; not all here within 60s → 408 |
| `modelaccess` | `CanUse` → 403; the `concurrent_sessions` rows, counting this request among what is open → 429; then the rate limits on the model → 429 + `Retry-After`, held for `route` to ask the body's `fallbacks` first when it names any |
| `payloadlog` | the prompt as the client sent it and the output as it received it, one line per request to `GROVE_PAYLOAD_LOG`. Runs only when that file is set **and** the key's `log_payloads` is on. See [The payload log](#the-payload-log) |
| `secrets` | for a team whose `secrets` is `redact`: every API key, token and private key in the prompt becomes `[SECRET:<format>]` before the request goes anywhere. A body it cannot read → 400. See [Secrets in a prompt](#secrets-in-a-prompt) |
| `route` | surface / sticky / region / capacity / least-in-flight, waiting up to `capacity_wait` for room; claims an in-flight slot, except on a vendor row |
| `meter` | **deferred** release + usage record — runs on disconnect, panic and dead upstream alike |
| `fallback` | runs the stages below again on the next model in the body's `fallbacks` when the one serving cannot (`domain.MovesModel`: a 5xx, a timeout, a retired model, or a key failure `retry` could not rotate away). See [Fallback models](../../../service/routing/README.md#fallback-models) |
| `retry` | runs the stages below again with another credential when a vendor's answer is the key's fault (`domain.Rotates`: a rate limit, a rejected key, an exhausted account, a model or a region the key is refused); counts every attempt against its key |
| `transform` | the registered body rewrites; re-encodes only if one changed something |
| `upstreamauth` | sets the forwarding headers, then the target's own auth: an engine's internal key and the ingress headers (`engineAuth`), or a vendor's key in its scheme (`vendorAuth`) |

Order is load-bearing in two places. `drain` sits above `auth`, so a restarting gateway answers the
same way whether or not the caller's key is any good. `meter` sits directly below `route`, because
`route` claims a slot and everything below it must give that slot back.

The ingress chain is the same machinery, six entries: `recover`, `accesslog`, `drain`,
`ingressauth`, `pick`, `upstreamauth`.

## Bodies that are not JSON

`model` decides routing and access, and on the multipart endpoints — `/v1/audio/transcriptions`,
`/v1/audio/translations`, `/v1/images/edits`, `/v1/files` — it arrives as a form field rather than a
JSON key. `body` branches on the content type and reads the form through a tee, stopping at `model`,
then hands the request on as the exact bytes the client sent: same boundary, same part ordering, same
encoding. A form never becomes a `transform.Body`, so the transform stage skips it rather than
trying to serialise a form as JSON.

A vendor route is the one exception to the exact bytes. Its model is sold under another id
(`upstream_model`), so `transform` re-encodes the form as it streams: every `model` field carries
the vendor's id — a second one after the file included, which would otherwise name a model the
caller was never granted — and every other part goes through unheld. The new length is not known
ahead, so the upload goes chunked, without a `Content-Length`. An engine route has no upstream id
and keeps the exact bytes.

Two consequences worth knowing:

- **No priority injection.** vLLM priority is written *into* the JSON body, and a form has nowhere to
  put it, so these requests run at the engine's default priority.
- **Memory is bounded by a threshold, not by file size.** A client that sends `model` before its file
  captures almost nothing. One that sends it last has to capture everything it walked past, and that
  goes to memory up to 1 MiB and to a temp file beyond — nginx's `client_body_buffer_size` split,
  for the same reason. The file is created in `os.TempDir()` and **unlinked immediately**, so the
  descriptor is the only handle and the space returns when the request ends, including if the
  process dies first. Set `TMPDIR` on the unit to move it. An unwritable spill directory logs once
  and falls back to memory, which `max_body_bytes` still bounds — an upload is not worth refusing
  over a full disk.
- A request that announces a `Content-Length` over `max_body_bytes` is refused before anything is
  read; a chunked one is caught mid-stream instead, after the route was already picked.
- **A form the rewrite cannot read is the client's.** `body` stops at `model`, so on a vendor route
  it is the rewrite that finds a form broken past it: no closing boundary, a part cut short, a body
  over the cap. The client gets the refusal `body` would have given — **400** `could not read
  request body`, **413**, **408** — and the hop reads `cut=client_left`: nothing is held against the
  vendor or its key. An engine is sent the form as it came and answers for it itself.
- **A format the vendor answers without usage is refused.** The same pass reads `response_format`:
  one the route's vendor lists (`vendor.RefusedFormats`: `srt` and `vtt` at Morph) is the client's
  **400**, as the answer would carry nothing to charge on. Why, and what would serve them, is in
  [vendor_quirks.md](../../../service/vendor/vendor_quirks.md).
- **Only what `body` reads is on a clock.** Every body `body` reads — a whole JSON body, a form up
  to its `model` — must arrive within 60 seconds of the headers or the request is a **408**: header
  timeouts stop at the headers, and without this a client dripping its body holds a goroutine and up
  to `max_body_bytes` of buffer for as long as it likes. The rest of a form streams through the
  proxy unbounded in time, on purpose: a deadline there would fail inside the hop, where a slow
  client reads as a failed upstream and counts against it.

## Realtime sessions

A WebSocket upgrade — `/v1/realtime`, a live transcription session — is a `GET` with no body at all,
so `body` takes the model from the **query string**, which is where the OpenAI realtime API puts it
(`?model=…`, and `?user=` for the session hint). It reads and restores nothing: stamping a
`Content-Length` on an upgrade breaks the handshake before it reaches an engine.

Everything else applies unchanged — the key is resolved, the grant is checked, and a route is picked
among the models that give `transcription`: the path is claimed by that output like
`/v1/audio/transcriptions`, so a model that declares its outputs without it is our 404. Two
consequences:

- **A session is billed as it runs.** `meter` is deferred, and for a hijacked connection the handler
  does not return until the session ends, so every `realtime_bill_every` (`10s`; `0s` turns it off)
  an open session accrues the seconds it has run since the last time, as a part under its own id
  (`<request id>:<n>`): a gateway that dies under a session has charged all but its last seconds. A
  part is only seconds whose price is a whole nano-USD — every second at a per-minute rate that is
  a multiple of 60 nano-USD, as $0.0033 a minute is; whole minutes at a rate that shares nothing
  with 60 — because the control plane allows for truncation once per request, and a part carries no
  `request_count`. At close the session records one `request_count` and what the parts left of its
  connected wall-clock duration (rounded up), so the parts add up to what one record at the end
  would have held. `audio_seconds` is priced when the pushed `pricing.counters` table includes it.
  There are no token counts: once the connection is hijacked the usage tee never sees a frame.
- **The in-flight slot is held for the whole session.** The capacity gate was written for requests
  measured in seconds, so a long realtime session makes its engine look busier than it is.
  `realtime_max_duration` defaults to `4h` (`0` disables it) to cap session length and force slot
  release and metering on runaway sessions; open sessions are also closed during drain so their
  deferred metering lands before exit.

`ModifyResponse` deliberately skips the usage tee on a `101`: ReverseProxy needs that body to stay an
`io.ReadWriteCloser` to write back to the engine, and wrapping it read-only fails the handshake
outright. Each `101` is tracked by the proxy as a session (`proxy/realtime.go`), which forwards
`CloseWrite` and holds both sides: the upstream's, and the client's once it is hijacked. The cap and
a drain close both, because closing the upstream alone leaves the handler blocked on a client that
stopped reading, its slot held and nothing metered.

A client that stops reading is not left to the cap. What the upstream sends is the client's to take,
and one that takes nothing of it for `upstream_read_timeout` is let go like a client that stopped
reading any other response: both sides closed, `cut=client_left`, the session metered up to then.
The clock runs only while there are bytes waiting on the client, so a session nobody is speaking
into is never cut by it, and neither is a slow client that keeps taking.

However it ends, the client sees the connection close, with no WebSocket close frame — the gateway
reads no frames and writes none — and the access line says who ended it: `reason` is `realtime
session reached realtime_max_duration`, `gateway draining` or `client stopped reading the realtime
session`, blank when either side hung up.

**Billed on the clock, not on what the vendor counted.** A session's `audio_seconds` are the seconds
it stayed connected. A socket left open and silent is billed like one that spoke, and a vendor that
bills the audio it heard, or tokens, charges us something other than what we charged. Billing what
the vendor reports instead means reading the session: taking each frame apart for its usage events,
turn by turn, and writing frames of our own. That is a gateway that terminates the WebSocket, not
this tunnel — a different hop, not a patch on this one. Worth considering only once a vendor's bill
and our seconds are seen to drift apart, which is Grove's vendor reconciliation to show.

## The payload log

The one place the gateway keeps customer content rather than metadata, so it is off twice over: the
box needs `GROVE_PAYLOAD_LOG`, and the key needs `log_payloads` (pushed on `key:<hash>` from its
team, read per request, so turning it takes effect on the next one). One JSON line per request, written when the
request ends — a client that hung up mid-stream still gets one, with what it had received:

`rid` (joins the access line), `key`, `team`, `model`, `fallback` (the model whose output this is,
when not the one asked for; else `-`), `path` (after the base's `/openai` or `/anthropic` strip),
`status`, `prompt`, `output`, `output_encoding` (only when `base64`), `prompt_bytes`,
`output_bytes`.

It sits between `modelaccess` and `route`: refusals above it (400, 401, 402, 403, 408, 413) leave no
line; everything from routing down does, once per request whatever `fallback` and `retry` did.

What is kept:

- **Text, whole.** `prompt` is the body as the client sent it, before any transform; `output` is
  what the client received, after the model swap, error event included. Never truncated.
  A stream is its raw `data:` frames, not reassembled text.
- **Inline media up to 256 KiB, as sent.** Past it — a `data:` URI anywhere, or base64 under
  `data` / `b64_json` (OpenAI `input_audio`, `audio`, generated images; Anthropic `source`) — the
  item becomes `[media image/png 834512 bytes sha256:9f2c…]`: its type, decoded size and the first
  16 hex of its hash, enough to match a file the customer sends without keeping it.
- **A file response** (`audio/*`, `image/*`, `video/*`, `application/octet-stream` — speech) is
  base64 with `output_encoding: "base64"` up to 256 KiB, else `[media audio/mpeg 2097152 bytes]`;
  the recorder stops holding it at the limit. The client gets every byte either way.
- **An upload** (transcription) is its form fields as a JSON object, each file a stand-in —
  `"file": "[file talk.mp3 audio/mpeg]"` — never the file. On a vendor route every part is there,
  whatever its place in the form: the form is walked whole on its way up, for its `model`. On a
  route to our own engine only the parts up to `model` are, since the rest streams up unread; `prompt_bytes` is the whole form's
  `Content-Length`, `-1` when chunked.
- **Realtime sessions are not logged**: once the connection is hijacked nothing passes the
  recorder.
- **Secrets, never.** Every format OpenRouter's Secrets guardrail detects ([the
  list](https://openrouter.ai/docs/guides/features/guardrails/secret-formats) — AWS, GitHub, GitLab,
  OpenAI, Anthropic, OpenRouter, Google, Stripe, Slack, npm, SendGrid, Hugging Face, Databricks,
  Atlassian, Doppler, Linear, Shopify, Telegram, age, JWTs, Bitcoin extended and Ethereum keys, PEM
  private keys, PyPI, DigitalOcean), and Grove's own keys (`gr_…`), becomes `[SECRET:<format>]`
  under OpenRouter's labels (`payloadsecrets.go`). A known prefix followed by at least 16 key
  characters is enough, whatever the length past that — OpenRouter's own rule for most formats, and
  a superset of its match where it pins a length or marker, so a key of an odd size still goes; the
  floor keeps names like `hf_token` intact. Two keep a strict shape because their prefix says too
  little: Ethereum (`0x` + exactly 64 hex) and JWT (three dotted parts). OpenRouter's two Bitcoin
  WIF formats are left out on purpose: they have no prefix, only a length and an alphabet ordinary
  ids share. A `BEGIN … PRIVATE KEY` cut off before its `END` line is redacted to the end of the
  text. It runs on every string in the prompt, output (each stream event on its own) and upload
  fields — but not inside inline media, where a base64 image can hold runs shaped like a key and
  redacting them would corrupt it — and not on a file response. What it misses: a secret the model
  streams across several events, anything without a known prefix (a password), and the shape-alikes
  it catches wrongly (an Ethereum transaction hash looks like a private key, as OpenRouter also
  accepts). A body with no secret and no big media is logged byte-for-byte; one with either is
  re-encoded.

A text response is held in memory until its line is written; a long stream for an opted-in user
costs its size.

## Secrets in a prompt

The payload log keeps secrets out of what we store. `secrets` keeps them out of what we send: for
a team whose `secrets` is `redact` (pushed on `team:<Grove Team>`, off by default), a key in the
prompt is replaced with `[SECRET:<format>]` before the request is routed, so no upstream, ours or
a vendor's, receives it. Same formats and placeholder as the log (`payloadsecrets.go`), less one:
`0x` and 64 hex is an Ethereum key and every transaction hash, and a prompt about a transaction
must arrive whole.

A wrong match in a log line harms nothing; in a request it breaks it. Anthropic refuses a
conversation whose thinking block was edited, an encrypted reasoning blob can hold a run shaped
like a key by chance, and a presigned image URL carries the access key id the vendor fetches it
with. So this stage opens only what the model reads as text (`prompttext.go`):

- Of the body, the fields `messages`, `input`, `system`, `instructions` and `prompt`. Tool
  definitions, `metadata` and every setting are never opened.
- Inside those, a string under `content`, `text`, `output`, `input` or `arguments`, or an item of
  a list under one of them, and every string inside an object under `input` or `arguments` (a
  tool call's arguments).
- Outside a tool call's arguments, never a `thinking` block's text or `signature`,
  `encrypted_content`, a reasoning `summary`, `data` (media, a document), a `url`, an id or a
  name.

Only a string that held a secret is rewritten, in place: the rest of the field is the client's
bytes, so a tool call's arguments keep their order and a number its spelling. A string with an
escape in it is decoded to be read and spelt again if it changed. When anything was replaced the
body's top-level fields are encoded again, as after any transform.

The caller is told in `X-Grove-Redacted: github-token, stripe-secret-key`, and the access line
carries the same as `redacted`. The secret itself is written nowhere. The payload log still
records the body as the client sent it, under its own wider redaction.

What to know before switching a team on:

- **The model reads the placeholder and may write it back.** An agent that read `.env` through a
  tool now knows `[SECRET:github-token]`; a command it writes with that fails. Nothing puts the
  key back in the answer.
- **It runs once, above `route`.** A retry and a fallback are sent what it left (`State.Forward`),
  never the client's own body.
- **It fails closed.** A body the walk cannot read is a 400, `request body could not be checked
  for secrets`, not a prompt forwarded unchecked.
- **What still goes up:** an upload and a realtime session (no JSON body), the model's own output,
  text outside the fields above, a password or any key without a known prefix, a key split across
  two strings.
- **Cost:** 11 to 15 ms a megabyte of body before the dial, 1 to 2 ms for a 100 KB request
  (2026-12-30, one laptop core).

## Correlation

Every request — admitted or refused, a health probe, a scrape, an admin call — gets a `uuid v7`
where the access line starts: time-ordered, opaque, canonical and overriding whatever the client
sent. It is answered as `X-Request-Id` and travels the hop under the same name: an ingress adopts
the gateway's id rather than minting one, and vLLM adopts `X-Request-Id` as its own request id, so
one grep for it crosses the gateway log, the ingress log and the engine log. Anthropic's SDK reads
`Request-Id`, which is never answered; its `_request_id` is blank.

Where it went — key, team, model, deployment, engine, upstream — is on the access line under
`rid`, not in the id. So is how it ended, as `cut`: `-` for a response that finished, else who ended it —
`client_left` (gone, or took nothing for the read timeout), `upstream_idle` (silent for the read
timeout) or `upstream` (its body broke off).
An upstream that ends a stream early but cleanly cannot be told from one that finished, and reads
`-`. On a provider route the vendor's own id is `upstream_rid` on that line and never reaches
the client; ours never reaches the vendor. `attempts` is how many times an upstream was dialled
for the request — 0 when it was refused before any, more than 1 when `retry` moved it to another
vendor key or `fallback` to another model. `model` is the one the client asked for; `fallback` is
the model that served instead, `-` when the one asked for did. `served_model` is the id the
upstream answered under when that is not the one the client knows the serving model by — a dated
snapshot, a vendor's own spelling of an alias — read off its usage line; `-` when it is the same,
or the answer named none.
An upload's line also carries `form`, holding whichever of `response_format`, `stream` and
`language` its form set, each cut at 32 bytes; one left out is not there, and with none set there
is no `form` at all. They are how an upload is answered and billed, so every team's line has them;
what else the form held is the payload log's. On a route to our own engine a field after `model`
is missing whether sent or not, since that form is not walked.

What the vendor said of the hop in its own headers is on the line too, and nowhere else — the
proxy strips every upstream header a client has no use for before the response goes on.
`upstream_attempts` is how many times Baseten ran the request on its side
(`X-Baseten-Model-Prediction-Attempts`); more than 1 is where a slow response went. On a refusal,
`retry_after` is how long the vendor asked for. `0` or `-` from an engine, and from a vendor that
sends none.

`failure_class` is what went wrong, one name per cause whichever vendor said it
(`domain.FailureClass`), `-` when nothing did. Read from the vendor's error body when `retry` read
it — every 4xx of a provider row — and from the status otherwise, since vendors disagree on which
status carries which fact:

| `failure_class` | Is | Then |
|---|---|---|
| `credential` | the key was rejected: a 401, `invalid_api_key`, `authentication_error`, "API key not valid", a bare 403 | next key; every key → 502 `upstream unavailable` |
| `quota` | the account is out of credit or over a cap: a 402, `insufficient_quota`, "credit balance", "spend limit" | next key; every key → 502 |
| `model_access` | this key cannot reach the model: `model_not_found`, `not_found_error` naming a model, `permission_error` | next key; every key → the vendor's answer |
| `region_blocked` | the vendor refuses the request's location: `unsupported_country_region_territory`, "location is not supported" | next key; every key → the vendor's answer |
| `rate_limit` | a 429, or rate-limit wording at any status but 401/403 | next key; the ring opens once more when spent |
| `model_gone` | the vendor retired the model: a 410, "deprecated", `model_decommissioned` | the vendor's answer; a fallback model |
| `transient` | the upstream broke: a 5xx, a connection refused or reset, a body that broke off | the vendor's answer, or 502; a fallback model |
| `timeout` | nothing came for `upstream_read_timeout`, before the headers (504) or after them (`cut=upstream_idle`) | a fallback model when before the headers |
| `cancelled` | the client left while the hop was in flight, or took none of its answer for `upstream_read_timeout` (`cut=client_left`); or left before any hop and its cancel failed a store read | nothing |
| `caller_fault` | the request itself was refused: a 400/409/413/415/422 with an error body | the vendor's answer, as sent |
| `unknown` | a 4xx carrying nothing recognised — an HTML 404 from a proxy in the way | the vendor's answer, as sent |

How big the request was is on the line too, each field absent when there was nothing to read it
from. `request_bytes` is the body as the client sent it (an upload's is the whole form's, `-1` when
chunked), what the payload line calls `prompt_bytes`. `stream` is whether that body asked for a
streamed answer. `tokens` is what the upstream reported, `prompt`, `completion` and `cached`: the
counts as read off its usage line, not the usage record's, which adds the passes a vendor bills
apart and lands each count under the pricing's counter. A stream cut before its usage line has no
`tokens`. `redacted` is each secret format the `secrets` stage replaced in the prompt, comma
separated, absent when it replaced none. `user_agent` is the client's own, `-` when it sent none, and `version` is the build that
served the request.

Where the time went is on the line as three groups, in milliseconds, none of which reaches the
client. `latency` is the split: `total_ms` = `upload_ms` + `gateway_ms` + `upstream_ms`, with
`upload_ms` the `body` stage (the wait for the client's body, and its decode), `ttfb_ms` the
client's first byte and `vendor_ms` the hop as the vendor's own clock
had it (`openai-processing-ms`, `-` from one that sends none). `gateway` is our share by stage —
`auth`, `quota`, `route` (its capacity wait included), `fallback` and `retry` (holding the
attempts they discarded, each of which has an attempt line), `transform`, `upstreamauth` — then
`respond`, ours between the upstream's first body byte and the client's, and `other`, every stage
and gap not named; the named phases and `other` sum to `gateway_ms`. A stage the request never reached is absent. `hop` is the upstream hop as
`net/http` traced it: `reused` (a pooled connection), `connect` and `tls` (0 when it was), `send` (our request
going out), `wait` (the upstream's silence before the first byte of its body — a vendor's headers
may come well before its first token, and that thinking is the vendor's), `stream` (that byte to
its last), `chunks` (body reads that brought bytes: one per upstream flush, about one per event on
a stream, a few on a unary answer) and `gap_max` (the longest silence between two of them, ms). A
stream that stalled short of the read timeout shows `gap_max` near `stream` with few `chunks`; one
the timeout cut shows `gap_max` at about the timeout with `cut=upstream_idle`. The group is absent
when nothing was dialled, and `latency.upstream_ms` is 0. A line that ran no stage and dialled
nothing — a health probe, an admin call — carries `latency.total_ms` alone.

A caller tags its own requests with `X-Grove-Metadata: app=hrms, trace=7f3a-91`, and the tags land
on the access line as `meta: {"app": "hrms", "trace": "7f3a-91"}`: which app spent a key several
apps share, or the caller's own correlation id. Up to 16 pairs in 2 KB; keys are 1-32 of `a-z 0-9 _ . -`,
values 1-128 printable ASCII without a comma, and a repeated key keeps its last value. Anything
else is a 400 before the request goes further. The tags are logged, never counted, and never sent
upstream. They do not pin routing; `X-Grove-Session` does that.

The access line describes the last attempt only. Every attempt before it — one the client never
saw, because `retry` or `fallback` held its answer and moved the request on — leaves a line of its
own in the same log, `msg="attempt"`, under the same `rid`:

| Field | Is |
|---|---|
| `attempt` | which dial failed, from 1; `0` for a model `route` could not place, so nothing was dialled |
| `model` | the model this attempt was on |
| `upstream`, `deployment`, `engine`, `served_model`, `upstream_rid`, `upstream_status`, `upstream_attempts`, `retry_after`, `reason`, `cut`, `failure_class` | as on the access line, for this attempt; `reason` is the pick's refusal when nothing was dialled, `upstream unavailable` or `upstream timed out` when the dial gave no status |
| `upstream_key` | id of the vendor credential dialled; `-` on an engine |
| `latency`, `gateway`, `hop` | as on the access line, for this attempt, from when it began; `ttfb_ms` and `respond` absent, the client never received this answer, and `upload_ms` 0, the body having arrived before it |
| `moved`, `to` | what the request moved to: `key` and the next credential's id, or `model` and the fallback |

A request that dialled three times is two `attempt` lines and one `access` line. A fallback passed
over without a dial (not granted, no route on this surface, takes less than the request carries)
is in the process log, `fallback skipped`.

## Add a middleware

One file in `transport/http/middleware/`, one `Register`, one name in the chain.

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

Then name it in `config.json` → `middleware`, and SIGUSR1. Nothing else changes. A name that is not
registered is refused and the running chain is kept.

If it needs something not on `Deps`, that is the signal to add it there — and to ask whether the
thing it needs belongs on the request path at all.

## Offload a decision to another service

A middleware, not a new abstraction: `offload("route")` above `route`, POSTing the decision inputs
under a deadline. On 200 it puts the answer in the state and `route` no-ops; on timeout or error it
logs and falls through. Fallback is chain order.

**The invariant if you build this: the remote decides, the gateway always claims.** A slow-but-alive
remote that answers after you gave up would otherwise claim a slot nothing ever releases, and that
engine leaves rotation permanently.

## Before changing something

- **Anything that claims an in-flight slot must release it.** `meter` does it in a `defer` for
  exactly this reason. One owner for that counter, always.
