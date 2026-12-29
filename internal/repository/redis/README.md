# What Redis holds

Grove pushes state; the gateway projects it into local Redis and never calls back. **These shapes
are the interface — changing one means changing `agent_sync.py` and `usage_pull.py` too.**

| Key | Type | Written by |
|---|---|---|
| `key:<sha256(secret)>` | hash | state push, `keys` section; its `spent:` fields by the gateway, beside `spend:` |
| `spend:<key prefix>` | hash, outlives its key | the gateway — what the key spent, whatever hash its secret has |
| `team:<Grove Team>` | hash | state push, `teams` section |
| `model_group:<Model Group>` | hash | state push, `groups` section |
| `deploy:<model>` | JSON array of routes | state push, `routes` section |
| `grove:state_hash` | hash | state push — per-section/bucket fingerprints of what this box holds |
| `lim:<team\|key>:<id>:<model>:<metric>:<window>:<bucket>` | counter, kept two windows | the gateway — see [Rate limiting](../../service/admission/README.md#rate-limiting) |
| `usage:<key prefix>:<YYYY-MM-DD>` | hash, one per key per UTC day it was served; `team` is the team the key's record named when its requests were counted, absent for a key the store does not hold | the gateway; set aside by `GET /grove-admin/usage`, or by the first request counted after the key moved to another team |
| `drained:<drain id>:<key prefix>:<YYYY-MM-DD>` | hash, kept `usage_retention` once acked; `team` as the live counter carried it | `GET /grove-admin/usage` renames a live counter here; so does the first request counted under another team, under a box-made drain id |
| `drain:unacked` | set of `<drain id>:<key prefix>:<YYYY-MM-DD>` | every counter set aside and not yet acked |
| `adjust:<id>` | string, 7 days | `POST /grove-admin/spend-adjust` — ids already applied |
| `accrued:<request id>` | string, 7 days | the accrue script — every request already landed, so one sent again lands nothing |
| `sticky:<session>` | string, 30m | the gateway |
| `inflight:<engine>` | sorted set, member = request id; never a vendor's URL | the gateway |
| `health:<target>` | counter, 60s | the gateway |
| `pk:<key id>` | hash, until taken | the gateway — what each vendor credential answered; read and deleted by `GET /grove-admin/provider-keys` |
| `counted:<attempt>` | string, 1 minute | the count script — attempts already landed in `pk:`, so one sent again lands nothing |

Nothing the control plane pushes carries a TTL. The push is hash-gated, so a record that expired
would stay missing until its section changed; only gateway-owned keys expire
(`TestPushedStateNeverExpires`).

## The records themselves

```
key:<sha256(secret)>       status  team  prefix  group (comma list)  allow  deny  limited  log_payloads
                           geography  budget  budget_window  spent:<YYYY-MM>  spent:total  limits
                           key_limits  cap_message
spend:<key prefix>         spent:<YYYY-MM>  spent:total
team:<Grove Team>          limited  log_payloads  limits  key_limits  cap_message  allowed_ips
model_group:<Model Group>  models
usage:<key prefix>:<day>   request_count  prompt_tokens  completion_tokens  total_tokens  cached_tokens
                           cache_write_tokens  cache_write_1h_tokens  audio_tokens  completion_audio_tokens
                           prompt_tokens_above_272k  cached_tokens_above_272k
                           cache_write_tokens_above_272k  completion_tokens_above_272k
                           audio_seconds
                           cost  key_spent  key_balance
                           p:<pricing id>:<priced counter>  p:<pricing id>:cost
```

`group` / `allow` / `deny` / `models` are comma lists; blank parses to a map that answers false
to everything, which is the fail-closed default. `group` holds every group the key is in, so a
name containing a comma would split — Grove refuses one. `team` is the Grove Team the key bills
to: the cache-salt namespace, the payload log's join field, and the record whose `limited`,
`log_payloads`, `cap_message` and `limits` are applied onto the key at resolve. `limits` there is
the team's rate limits (its tier's rows, `metric:window:value[:model]`; the window is blank on a `concurrent_sessions` row), counted under the team;
`key_limits` on the team is its per-key rows, counted under each of its keys on its own, every
model together (no row names a model);
`key_limits` on the key is what a control plane that kept rows on the key wrote, and wins while
the key still carries any. The same four fields on the key
record are what a control plane from before teams wrote: `limited`, `log_payloads` and
`cap_message` are read only while the store holds no team record, `limits` only while the key
still carries any. `budget_window` stays the key's: it names which `spent:` field its cap reads,
and the accrual, the adjustment and the spend read all take it off the key's record.

`allowed_ips` on the team is a comma list of CIDR ranges its keys may be used from, matched against
the connection's own address, never a forwarding header; blank is anywhere. It lives on the team's
record alone, and a push carrying a range that does not read is refused.

`budget` / `spent:<YYYY-MM>` are the credit gate. `budget` is the key's cap, nano-USD, 0
until Grove sets one; Grove keeps Σ caps within the team's tier limit. `spent:<YYYY-MM>` is this
Redis's own counter for the UTC month: every metered request moves this month's field, a push
never does, and only `spend-adjust` corrects it. A new
month is a field not yet written, which reads 0, so nothing resets and nothing runs at midnight;
earlier months' fields stay behind (about 20 bytes a key a month) and nothing gates on them.

The counter is in `spend:<key prefix>`, a record no push writes or deletes. A key whose secret was
rotated arrives under its new hash with the same prefix while the old hash's record is pruned, so
it counts on from what it spent, and the old secret resolves nothing from that push on. A spend
record outlives its key (about 100 bytes a revoked key). The key's own record holds the same
`spent:` fields, from before `spend:` existed: a charge and an adjustment move both, and every read
takes the larger. A build from before the split therefore comes back to whole counters, except for
a key rotated since, whose new record counts from the rotation; and what that build counts on a
shared store still gates the key. The `carry_spend` [patch](#patches) raises each spend record to
its key record's fields, never lowering one: the one-off that brings the old counters across, which
a key needs before its first rotation. It runs only on a box in maintenance with no request in
flight, so nothing from before the split is still charging the key records. While both
are read, a correction below zero on one of them is hidden by the other: the key is gated early,
never late.
`budget_window` picks the field: `month` (or blank) is the above; `total` lands and reads every
spend under the one field `spent:total`, which never turns over, so a key capped for life (a trial
key) stays spent once spent. The accrue and adjust scripts read the window off the record, so a
spooled line replayed after a push lands where the key now counts; a push naming a window this
binary cannot gate is refused whole (400). A charge names the key by its hash, so one still running
or spooled when its secret is rotated finds no record and is metered but not counted against the
cap. This
box's balance for the key is `budget − spent`; Grove keeps the team's own from the pulled usage and
audits the two every pull. `spent >= budget` → 402 `credit balance
exhausted`, or its team's `cap_message` when the push carried one (`billing_error` on the Anthropic
surface either way), at `quota` before the body is read, and
`/v1/models` refuses through the same `Evaluate`. `limited` is the control plane's verdict on the
team and refuses alike. A key pinned by `geography` lives on one store, so its gate is exact —
every gateway on that store moves the one counter — and a team's keys elsewhere spend their own
caps; `limited` from the pull is the backstop once the team as a whole is out.

`deploy:<model>` is a JSON array, replaced whole:

```json
[{
  "engine_url":   "https://10.0.0.9/e/md-00007",
  "internal_key": "<the engine's own key>",
  "healthy":      true,
  "region":       "ap-south-1",
  "capacity":     1024,
  "deployment":   "MD-00007",
  "server":       "INF-1",
  "kind":         "direct",
  "pricing":      {"id": "mp-a1", "rates": {"prompt_tokens": 3000000000, "completion_tokens": 15000000000}}
}]
```

`engine_url` is a **base**; the path the client asked for is appended to it. `in_flight` is
computed here and never pushed — the control plane has no view of what is running right now.
`input_modalities` and `output_modalities` are what the model takes and gives (`["text","image"]`,
`["text"]`), stamped on every row of the model. The outputs are the path gate: chat and messages
need `text`, `/v1/embeddings` needs `embeddings`, `/v1/audio/transcriptions`, `/translations` and
`/v1/realtime` need `transcription`; a model that does not give it is our own 404 before anything is dialled, and
any other path is nobody's to refuse. The inputs are read only for a fallback, which is passed over
when it lacks what the request carries (see [Fallback models](../../service/routing/README.md#fallback-models)). A row that declares nothing — one pushed before
the control plane said — is unrestricted and not judged. There is no `modality` field: a push
that carries one is refused like any unknown field.
`display_name` is the model's name for a person (`GLM 5.3 Flash`), stamped on every row of the
model and absent when it has none. Only `/anthropic/v1/models` reads it, as that list's
`display_name`; without it the list shows the id.
`supported_reasoning_efforts` is the reasoning efforts the model takes (`["none","low","high"]`),
stamped on every row of the model and absent when it has none. `/v1/models` lists it, and `route`
refuses a request naming another when this is the model asked for: 400
`<model> does not take reasoning effort <word>; it takes …` before the dial. A row without it takes
any effort, as does a request that names none.
`fallback_reasoning_effort` is the effort the model runs at as a fallback when the request names one
it does not list; absent, such a request is sent with no effort and the model runs at its default
(the `fallbackeffort` transform).
`pricing` is the Model Pricing in force — its id and its sell price per counter, nano-USD per unit
(Mtok, minute, request) — stamped on every row of the model. A gateway serves no row
without one; an ingress is pushed none and reads none.

A `kind: "provider"` row dials a third-party vendor instead of anything we run, and carries its
own fields. A model's rows are all provider rows or none; a mixed push is a 400, and so is one whose
`vendor` the gateway has not met (`vendor.Names()`), before any of it lands:

```json
[{
  "engine_url":     "https://api.anthropic.com",
  "internal_key":   "",
  "credentials":    [{"id": "<key row id>", "secret": "<the vendor's API key>"}, ...],
  "key_selection":  "round_robin",
  "healthy":        true,
  "capacity":       0,
  "vendor":         "anthropic",
  "kind":           "provider",
  "upstream_model": "claude-sonnet-4-5-20250929",
  "headers":        {"anthropic-beta": "interleaved-thinking-2025-05-14"},
  "body":           [{"field": "inference_geo", "value": "us", "add_if_absent": true}],
  "on_client_disconnect": "complete",
  "dialect":        "anthropic",
  "denied_tools":   ["web_search_20250305", "web_search_20260209", "code_execution_20260521"],
  "skip_quirks":    []
}]
```

`skip_quirks` names the rewrites of the vendor's type (`internal/service/vendor/`, one type per
vendor) this model is not given: the type says what the vendor does, the row says which of its
models does otherwise — an OpenAI model that does not reason keeps its `temperature`
(`default_sampling`) and its tools need no `reasoning_effort: "none"` (`unreason_with_tools`).
A name is the method's in snake case; `vendor.QuirkNames()` is every name, each vendor type's
`Quirks()` the ones that vendor has (the rest change nothing for its models, so there is nothing
to switch off), and a push naming one the gateway does not know is a 400 before any of it lands,
like a mixed push. Empty, or absent on a
row pushed before the field existed, gives every rewrite. It works on a row we run too
(`usage_per_chunk`).

`body` is the top-level fields the control plane sets on the request body, a Model Provider's
Extra Body rows: `value` is any JSON, and it replaces what the caller sent, who is told in
`X-Grove-Changed`. With `add_if_absent` it is added to a request that did not carry the field,
without it only a request that carried the field is rewritten. The `providerbody` transform writes
them first, so the gateway's own `model` and `stream_options` land on top, and `service_tier`,
`speed` and `inference_geo` are not dropped when a row sets them. A row with no `field` or no JSON
`value` is a 400 before any of the push lands. Absent on a row pushed before the field existed.

`on_client_disconnect` is what a hop on the row does once its client has gone, a Model's On Client
Disconnect or else its Model Provider's: `"complete"` reads the upstream to its end and meters the
usage it reports there, `"cancel"` or nothing lets the upstream go at once and meters what had
arrived. Any other word is a 400 before any of the push lands.

`denied_tools` is what the vendor would run on its own side and bill outside the token counts,
which nothing here meters: a `tools[].type` or a top-level request field, as the control plane's
Denied Tool rows list them for that vendor. `route` reads every `tools[].type` and every top-level
field off the client's own bytes and drops a row that denies one of them; when no row of the model
is left, the request is a 400 `<model> does not run <name>` in the surface's own envelope, before
any dial and above `meter`, so it bills nothing. A row that denies nothing runs everything, which
is every row we run ourselves. A fallback whose rows deny the tool is passed over like one that lacks an input. Deleting
a Denied Tool row is how a tool is let through once it is priced. The list is a deny list, so a
tool a vendor adds tomorrow runs until its row exists.

`upstream_model` is what the `modelmap` transform puts in `body.model`; blank means send the
caller's unchanged, which is every route we run ourselves — an engine is started under the Grove
id. A realtime upgrade carries its model in the query string and has no body for a transform to
rewrite, so the same substitution is applied to `?model=` in the transform stage. Access, routing, metering and `/v1/models` all key on the id the caller sent, so the rewrite
cannot desync a grant from a route. On a provider hop the client's `Authorization` is deleted
rather than replaced, the vendor's own key goes in the header its `dialect` expects (`x-api-key`
for an Anthropic-shaped front, plus `anthropic-version` on Anthropic's own; a Bearer for an
OpenAI-compatible one and for an Anthropic front whose `vendor.Headers` says it reads one), the
row's own `headers` go on first so the type's win, and the
certificate is verified whatever `upstream_tls_verify` says — that hop leaves our network carrying
someone else's key.

`credentials` is every key the control plane holds with the vendor, each under the id it is
counted by, in ring order; `internal_key` stays blank on a provider row and is the one-key spelling
an engine or ingress row keeps (`Keyring()` reads either). `route` takes the keys in turn, one
cursor per ring in this process — a vendor's ring is the same on every model it serves, so its keys
share the turn across models, which is how the limits they share are drawn on evenly; two gateways
each take even turns without agreeing on whose it is. `key_selection` is carried for the day there
is a second strategy. A session still changes key between requests, so a vendor's prompt cache is
per credential, and per tenant within one (`cachekey`). The `retry` stage then walks on round the
ring from the loser, on the key's own
failures only (`domain.Rotates`): a **rate limit** spends the key — each is tried once, then the
rate-limited ones are opened once more, since a quota window may have slid — and a **rejected
key, an exhausted account, a model or a region the key is refused** retires it for the rest of the
request (`domain.Retires`). A provider row's 4xx is read to its end (64 KiB) before it is classed,
because each of those hides under one status or another — OpenAI's 429 `insufficient_quota`,
Anthropic's 400 "credit balance", a 404 `model_not_found` — and is classed on what it says
(`domain.FailureClass`; the classes are on the [access line](../../transport/http/middleware/README.md#correlation)).
A second rate-limit exhaustion, and every key refused the model or the region, is the client's
answer, headers and body as the vendor sent them. A rejected key or an exhausted account the ring
cannot move off — every key refused, a single key, an engine's own — never is (`domain.Exhausts`):
the client gets the gateway's **502** `api_error` `upstream unavailable`, which refusal it was told
to nobody outside; the access line says `failure_class="credential|quota"` with the vendor's
status in `upstream_status`, and the error log keeps the vendor's own words with the key id
(`upstream failed`, the line every failure of the upstream's leaves). Nothing else is retried: a
502 on one key is a 502 on the next. A held attempt leaks nothing to the client; the request is
billed once whatever it walked, and the access line's `attempts` counts the dials. Every attempt
lands once in `pk:<key id>`
(`requests`, `ok`, `rate_limited`, `unauthorized`, `unpaid`, `forbidden`, `rejected` — the three
before it together — `failed`, `last_used`, `last_rate_limited`) until
`GET /grove-admin/provider-keys?ids=a,b` takes it.

`dialect` is the API shape the row speaks, `openai` or `anthropic`, and nothing translates between
them: a request reaches only rows of its surface's dialect. A vendor with both fronts is two rows. On
a row we run, blank means both, since vLLM answers both natively; on a provider row, blank is
malformed and the row serves nothing.

A provider route is also **deny-by-default on the surface check**. `Serves` is generous to an engine
because an engine answers on more than the OpenAI core (`/tokenize`, `/v1/rerank`), but a vendor is a
closed set we already know, so `ServesRoute` holds it to its dialect's paths — `/v1/chat/completions`,
`/v1/embeddings`, `/v1/audio/transcriptions` and `/v1/realtime` for `openai`, `/v1/messages` for
`anthropic` — and, like an engine, to what its
model gives (`output_modalities`: a chat model is not dialled for embeddings, nor an embedding model
for chat). Anything else is our 404 at `routing.Pick`, above `meter`, instead of a round trip that
comes back as theirs. The paths are one table, `vendorPaths` in `domain/dialect.go`, path → dialect:
serving another (`/v1/responses` for `openai`, say) is a row there.

The surface is not read off the path. Each base (`/openai`, `/anthropic`) strips its prefix before
the chain runs, so below it `/openai/v1/chat/completions` and `/anthropic/v1/messages` are both
`/v1/…`; the base records the surface on the request as it strips (`respond.WithDialect`), and
everything below — `routing.Request.Dialect`, the refusal's shape, the proxy's own errors — reads
`respond.Dialect`. Unmarked is OpenAI, the shape the gateway's own root routes answer in. Root
serves no dialect: a data path there is a 404 naming the base it belongs under.

## Backwards compatibility that is still load-bearing

- A control plane still sending a `users` section is refused 400 by name: the policy moved onto the
  key in one cut, and this binary must land on a box before that control plane pushes to it.
- A route with no `kind` is `direct`, which is what every route pushed before the split was.
- A route with no `upstream_model` sends the caller's `model` unchanged, which is what every route
  pushed before the vendor split did.

## Patches

A release that changes what the store already holds ships a patch in `patches/`: one file, and one
line in `all` (`patches/patches.go`), which is also the order they are meant to run in.
`Store.Patches` names them and `Store.Migrate` runs the one named; `GET /grove-admin/patches` and
`POST /grove-admin/migrate` are their only callers.

Nothing here records what ran. The control plane does, per store: it asks a box what it ships, asks
for each patch its record does not hold as done, and keeps every run, running, done or failed. It
also puts every gateway on the store in maintenance first, which is why a patch runs once per store
and not once per box.

- Safe to run again. A run that was cut short, or one the control plane lost the answer to, is
  asked for again.
- It adds the new shape or deletes the old one, never both. The release that moves data adds; a
  later one deletes, once no binary reads the old shape. Either half is then safe to stop midway.
- It owns its Lua whole and borrows nothing from the scripts the store runs live, so a later change
  to those cannot change what a patch does.
- It answers one line saying what it did. The control plane keeps that line, so word it for a person.
- Its name is what the control plane's record is kept under: never rename one that has shipped.
- Delete the file and its line once every store's record holds it as done.

Every run is in the box's patch log (`GROVE_PATCH_LOG`, the process log when blank): `patch started`,
then `patch ran` with what it did or `patch failed` with why, each with the patch's name, the
build's `version` and, at the end, `duration_ms`. A start with no end after it is a run the process
did not survive. A failure is in the error log as well.

A patch that fails is answered as a 500 naming it. Nothing is undone: Redis rolls
nothing back, a script that errors keeps what it had written, and the rules above make a half-run
store one the binary reads correctly and the next run finishes.

## Add a storage backend

Implement the interface in `repository/repository.go` and wire it in `cmd/pathway/main.go`.
Nothing in `service/` knows which one it got. For a second destination (say a local SQLite archive
of usage), a decorator holding two `repository.Usage` values is the whole change — the primary's
error is returned, the archive's is logged.
