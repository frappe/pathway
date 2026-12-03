# repository/redis: Redis keys, fields and TTLs

## Purpose

This file describes what pathway keeps in Redis: every key, its fields and its TTL. Grove pushes state, pathway writes it to the store, and pathway never calls Grove. The key and field shapes are the interface between Grove and pathway. This file does not describe the admin endpoints that write the keys: see [service/provisioning](../../service/provisioning/README.md).

Main sections:

- [Redis keys](#redis-keys)
- [The records themselves](#the-records-themselves)
- [Add a storage backend](#add-a-storage-backend)
- [Failure behavior](#failure-behavior)
- [Constraints](#constraints)

## Redis keys

| Key | Type and TTL | Written by |
|---|---|---|
| `key:<sha256(secret)>` | hash, no TTL | The state push, `keys` section. pathway writes `spent:<YYYY-MM>`. See [Key record](#key-record). |
| `team:<Grove Team>` | hash, no TTL | The state push, `teams` section. See [Team record](#team-record). |
| `model_group:<Model Group>` | hash, no TTL | The state push, `groups` section. See [Model group record](#model-group-record). |
| `deploy:<model>` | JSON array of routes, no TTL | The state push, `routes` section. See [Route table](#route-table). |
| `grove:state_hash` | hash, no TTL | The state push. It holds one fingerprint for each section or bucket of the state that this box holds. |
| `lim:team:<id>:<model>:<metric>:<window>:<bucket>`, `lim:key:<id>:<metric>:<window>:<bucket>` | counter, kept for two windows | pathway. See [Rate limiting](../../service/admission/README.md#rate-limiting). |
| `usage:<key prefix>:<YYYY-MM-DD>` | hash, one for each key and each UTC day | pathway. See [Usage counters](#usage-counters). |
| `drained:<drain id>:<key prefix>:<YYYY-MM-DD>` | hash, kept for `usage_retention` after the acknowledgement | A usage drain renames a live counter to this key. See [Usage counters](#usage-counters). |
| `drain:unacked` | set of `<drain id>:<key prefix>:<YYYY-MM-DD>` | It holds every counter that is set aside and not yet acknowledged. |
| `adjust:<id>` | string, 7 days | `POST /grove-admin/spend-adjust`. It holds the ids that are already applied. |
| `accrued:<request id>` | string, 7 days | The accrue script. It marks every request that already landed, so a request that is sent again lands nothing. |
| `sticky:<session>` | string. 30m for a session that the client names, `synthetic_session_ttl` for a synthetic session. | pathway. See [Session affinity](../../service/routing/README.md#session-affinity). |
| `inflight:<engine>` | sorted set. Each member is a request id. | pathway. It never writes this key for the URL of a vendor. |
| `health:<target>` | counter, 60s | pathway. See [Passive ejection](../../service/routing/README.md#passive-ejection). |
| `pk:<key id>` | hash, kept until Grove takes it | pathway. `GET /grove-admin/provider-keys` reads and deletes it. See [Vendor key stats](#vendor-key-stats). |
| `counted:<attempt>` | string, 1 minute | The count script. It marks every attempt that already landed in `pk:`, so an attempt that is sent again lands nothing. |

Nothing that Grove pushes has a TTL. The push is hash-gated: a record that expired would stay missing until its section changed. Only the keys that pathway owns expire. `TestPushedStateNeverExpires` checks this rule.

## The records themselves

This listing shows the fields of each hash record:

```
key:<sha256(secret)>       status  team  prefix  group (comma list)  allow  deny  limited  log_payloads
                           geography  budget  budget_window  spent:<YYYY-MM>  spent:total  limits
                           key_limits  cap_message
team:<Grove Team>          limited  log_payloads  limits  key_limits  cap_message
model_group:<Model Group>  models
usage:<key prefix>:<day>   request_count  prompt_tokens  completion_tokens  total_tokens  cached_tokens
                           cache_write_tokens  cache_write_1h_tokens  audio_tokens  completion_audio_tokens
                           prompt_tokens_above_272k  cached_tokens_above_272k
                           cache_write_tokens_above_272k  completion_tokens_above_272k
                           audio_seconds
                           cost  key_spent  key_balance
                           p:<pricing id>:<priced counter>  p:<pricing id>:cost
```

The subsections describe the records in this order:

- The key and its team: [Key record](#key-record), [Comma lists](#comma-lists), [Team policy on a key](#team-policy-on-a-key), [Budget and spend](#budget-and-spend).
- The other pushed hashes: [Team record](#team-record), [Model group record](#model-group-record).
- Usage: [Usage counters](#usage-counters).
- Routes: [Route table](#route-table), [Modalities](#modalities), [Pricing](#pricing), [Vendor rows](#vendor-rows).
- Fields of a vendor row: [`skip_quirks`](#skip_quirks), [`denied_tools`](#denied_tools), [`upstream_model`](#upstream_model), [`dialect`](#dialect).
- Vendor hops: [Headers on a vendor hop](#headers-on-a-vendor-hop), [`credentials` and key rotation](#credentials-and-key-rotation), [Retry after a key failure](#retry-after-a-key-failure), [Vendor key stats](#vendor-key-stats).
- Paths: [Paths that a vendor row serves](#paths-that-a-vendor-row-serves), [Surface of a request](#surface-of-a-request).

### Key record

- Key: `key:<sha256(secret)>`
- Type: hash
- TTL: none
- Written by: the state push, `keys` section. pathway writes only the `spent:` fields.

| Field | Written by | Meaning |
|---|---|---|
| `status` | Grove | pathway serves only an `active` key. See [admission](../../service/admission/README.md). |
| `team` | Grove | The Grove Team that the key bills to. See [Team policy on a key](#team-policy-on-a-key). |
| `prefix` | Grove | The key prefix. It is in the name of the usage counters of the key. |
| `group` | Grove | Every group that the key is in, as a comma list. See [Comma lists](#comma-lists). |
| `allow`, `deny` | Grove | Comma lists. See [Comma lists](#comma-lists). |
| `limited`, `log_payloads`, `cap_message`, `limits` | Grove | Team fields on the key record. See [Team policy on a key](#team-policy-on-a-key). |
| `key_limits` | Grove | Rate limit rows on the key itself. See [Team policy on a key](#team-policy-on-a-key). |
| `geography` | Grove | The geography pin of the key. See [Budget and spend](#budget-and-spend). |
| `budget` | Grove | The cap of the key, in nano-USD. See [Budget and spend](#budget-and-spend). |
| `budget_window` | Grove | `month`, blank or `total`. It selects the `spent:` field that the cap reads. |
| `spent:<YYYY-MM>` | pathway | The spend counter of this store for one UTC month. |
| `spent:total` | pathway | The spend counter of a key whose `budget_window` is `total`. |

### Comma lists

`group`, `allow`, `deny` and `models` are comma lists.

- A blank list parses to a map that answers false to everything. This is the fail-closed default.
- `group` holds every group that the key is in. A group name that contains a comma would split into two names, so Grove refuses such a name.

### Team policy on a key

`team` is the Grove Team that the key bills to. pathway uses it for three things:

- the namespace of the cache salt
- the join field of the payload log
- the team record that pathway applies to the key when it resolves the key

From the team record, pathway applies `limited`, `log_payloads`, `cap_message` and `limits` to the key.

| Field | Record | Behavior |
|---|---|---|
| `limits` | team | The rate limits of the team: the rows of its tier, as `metric:window:value[:model]`. pathway counts them under the team. |
| `key_limits` | team | The per-key rows of the team. No row names a model: pathway counts the rows under each key separately, with every model together. |
| `key_limits` | key | Rows on the key itself. They have priority over the per-key rows of the team while the key holds any. |
| `limited`, `log_payloads`, `cap_message` | key | pathway reads them only while the store holds no team record. |
| `limits` | key | pathway reads it only while the key holds any rows. |

`budget_window` is always on the key record. It names which `spent:` field of the key the cap reads. The accrual, the adjustment and the spend read all take the window from the record that holds the counter.

### Budget and spend

`budget` and `spent:<YYYY-MM>` are the credit gate.

- `budget` is the cap of the key, in nano-USD. It is 0 until Grove sets one. Grove keeps the sum of the caps of a team within the tier limit of the team.
- `spent:<YYYY-MM>` is the counter of this store for the UTC month. Every metered request moves the field of the current month.
- A push never moves `spent:<YYYY-MM>`, because the push is an HSET of the fields that it names. Only `spend-adjust` corrects it.
- A new month is a field that is not yet written, and it reads as 0. Thus nothing resets and no job runs at midnight.
- The fields of earlier months stay, at about 20 bytes for each key and month. Nothing reads them.

`budget_window` selects the field:

| `budget_window` | Field | Behavior |
|---|---|---|
| `month` or blank | `spent:<YYYY-MM>` | As described above. |
| `total` | `spent:total` | pathway writes and reads every spend in this one field, which never resets. Thus a key with a cap for life, such as a trial key, stays spent. |

The accrue script and the adjust script read the window from the record. Thus if the spool replays a line after a push, the spend lands where the key now counts. If a push names a window that this binary cannot gate, pathway refuses the whole push with 400.

The balance of the key on this box is `budget − spent`. Grove keeps the balance of the team from the pulled usage. Grove audits the two figures at every usage pull.

pathway refuses a key in these cases:

- `spent >= budget`. The answer is 402 `key credits exhausted`. If the push carried a `cap_message` for the team, the 402 has that message.
- `limited` is set. `limited` is the verdict of Grove on the team. The answer is 402 `key credits exhausted`, also when a `cap_message` exists.

On the Anthropic surface, the error type is `billing_error` with either message. The `quota` stage refuses before pathway reads the body. `/v1/models` refuses through the same `Evaluate`.

A key that is pinned by `geography` is on one store. Every gateway on that store moves the same counter, so the gate of the key is exact. The keys of the team on other stores spend their own caps. When the team as a whole has no balance left, `limited` from the usage pull stops its keys.

### Team record

- Key: `team:<Grove Team>`
- Type: hash
- TTL: none
- Written by: the state push, `teams` section

| Field | Written by | Meaning |
|---|---|---|
| `limited` | Grove | The verdict of Grove on the team. See [Budget and spend](#budget-and-spend). |
| `log_payloads` | Grove | The payload log flag for the keys of the team. |
| `limits` | Grove | The rate limits of the team. |
| `key_limits` | Grove | The per-key rate limit rows of the team. |
| `cap_message` | Grove | The message of the 402 when the cap of a key is spent. |

pathway applies these fields to a key when it resolves the key. See [Team policy on a key](#team-policy-on-a-key).

### Model group record

- Key: `model_group:<Model Group>`
- Type: hash
- TTL: none
- Written by: the state push, `groups` section

| Field | Written by | Meaning |
|---|---|---|
| `models` | Grove | A comma list. See [Comma lists](#comma-lists). |

### Usage counters

| Key | Role |
|---|---|
| `usage:<key prefix>:<YYYY-MM-DD>` | The live counter. pathway keeps one hash for each key and each UTC day on which it served the key. |
| `drained:<drain id>:<key prefix>:<YYYY-MM-DD>` | A counter that is set aside. After the acknowledgement, pathway keeps it for `usage_retention`. |
| `drain:unacked` | A set of `<drain id>:<key prefix>:<YYYY-MM-DD>`. It holds every counter that is set aside and not yet acknowledged. |

pathway sets a live counter aside in two cases. In each case it renames the `usage:` hash to a `drained:` hash.

- Grove calls `GET /grove-admin/usage`. See [Usage pull](../../service/provisioning/README.md#usage-pull).
- pathway counts the first request after the key moved to a different team. This rename uses a drain id that the box makes.

| Field | Written by | Meaning |
|---|---|---|
| `team` | pathway | The team that the key record named when pathway counted the requests. It is absent for a key that the store does not hold. |
| Every other field in the listing | pathway | The counters of the metering service. See [metering](../../service/metering/README.md). |

A `drained:` hash keeps the `team` of the live counter.

### Route table

- Key: `deploy:<model>`
- Type: a JSON array of rows. A push replaces the whole array.
- TTL: none
- Written by: the state push, `routes` section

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

A row is one of two types. A vendor row has `kind: "provider"`, and pathway dials a vendor for it. Every other row is a self-hosted row: pathway dials an engine or an ingress for it.

| Field | Meaning |
|---|---|
| `engine_url` | A base URL. pathway appends the path that the client asked for. |
| `internal_key` | The single key of an engine row or an ingress row. See [`credentials` and key rotation](#credentials-and-key-rotation). |
| `healthy`, `region`, `capacity` | Inputs to the pick of a row. See [routing](../../service/routing/README.md). |
| `deployment`, `server` | The Model Deployment and the box of the row. See `Route` in `internal/domain/route.go`. |
| `kind` | The type of the row. An empty `kind` means `direct`. |
| `input_modalities`, `output_modalities` | What the model takes and what it gives. See [Modalities](#modalities). |
| `pricing` | The Model Pricing in force. See [Pricing](#pricing). |

pathway computes `in_flight` and Grove never pushes it. Grove cannot see what runs at this moment.

### Modalities

`input_modalities` and `output_modalities` are what the model takes and what it gives, for example `["text","image"]` and `["text"]`. Grove stamps them on every row of the model.

The outputs are the path gate:

| Path | Output that the model must give |
|---|---|
| chat and messages | `text` |
| `/v1/embeddings` | `embeddings` |
| `/v1/audio/transcriptions` and `/translations` | `transcription` |

- If the model does not give the output, pathway answers its own 404 before it dials an upstream.
- This gate refuses no other path.
- pathway reads the inputs only for a fallback model. It passes over a fallback model that lacks what the request carries. See [Fallback models](../../service/routing/README.md#fallback-models).
- A row that declares no modalities is unrestricted, and pathway does not check it.
- pathway refuses a push that carries a `modality` field, as it refuses any unknown field.

### Pricing

`pricing` is the Model Pricing in force. It holds the id of the pricing and its sell price for each counter. The price is in nano-USD for each unit (Mtok, minute, request). Grove stamps it on every row of the model.

- A gateway serves no row that has no `pricing`.
- Grove pushes no `pricing` to an ingress, and an ingress reads none.

### Vendor rows

For a vendor row, pathway dials a vendor, not an engine or an ingress. A vendor row has its own fields:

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
  "dialect":        "anthropic",
  "denied_tools":   ["web_search_20250305", "web_search_20260209", "code_execution_20260521"],
  "skip_quirks":    []
}]
```

| Field | Meaning |
|---|---|
| `credentials` | Every key that Grove holds with the vendor. See [`credentials` and key rotation](#credentials-and-key-rotation). |
| `key_selection` | Carried so that a second strategy can be added later. |
| `internal_key` | Blank on a vendor row. |
| `vendor` | The name of the vendor. The gateway must know it (`vendor.Names()`). |
| `upstream_model` | The model name that pathway sends to the upstream. See [`upstream_model`](#upstream_model). |
| `headers` | Headers of the row for the vendor hop. See [Headers on a vendor hop](#headers-on-a-vendor-hop). |
| `dialect` | The API shape of the row: `openai` or `anthropic`. See [`dialect`](#dialect). |
| `denied_tools` | Tools that the vendor would run and bill outside the token counts. See [`denied_tools`](#denied_tools). |
| `skip_quirks` | The rewrites of the vendor type that this model does not get. See [`skip_quirks`](#skip_quirks). |

The rows of one model are all vendor rows, or none is. pathway refuses these pushes with 400 before it stores any part of them:

- a push that mixes vendor rows and self-hosted rows for one model
- a push with a `vendor` that the gateway does not know (`vendor.Names()`)

### `skip_quirks`

`skip_quirks` names the rewrites of the vendor type that this model does not get. The vendor types are in `internal/service/vendor/`, one type for each vendor. The type says what the vendor does. The row says which models of the vendor do otherwise.

Example: an OpenAI model that does not reason.

- It keeps its `temperature` (`default_sampling`).
- Its tools need no `reasoning_effort: "none"` (`unreason_with_tools`).

Rules for the names:

- A name is the name of the method, in snake case.
- `vendor.QuirkNames()` gives every name.
- The `Quirks()` of a vendor type gives the names that the vendor has. The other names change nothing for its models, so there is nothing to switch off.
- If a push names a quirk that the gateway does not know, pathway refuses it with 400 before it stores any part of it. A mixed push gets the same refusal.
- If `skip_quirks` is empty or absent, the model gets every rewrite.
- `skip_quirks` also works on a self-hosted row (`usage_per_chunk`).

### `denied_tools`

`denied_tools` lists what the vendor would run on its own side and bill outside the token counts. pathway does not meter such use. An entry is a `tools[].type` or a top-level request field. The entries are the Denied Tool rows that Grove holds for that vendor.

The `route` stage applies the list:

1. `route` reads every `tools[].type` and every top-level field from the bytes that the client sent.
2. `route` drops each row that denies one of them.
3. If no row of the model is left, pathway answers 400 `<model> does not run <name>` in the envelope of the surface.

The refusal comes before any dial and above `meter`, so pathway bills nothing.

- A row that denies nothing runs everything. Every self-hosted row is such a row.
- pathway passes over a fallback model whose rows deny the tool, as it does for one that lacks an input.
- To let a tool through after it has a price, delete its Denied Tool row.
- The list is a deny list. Thus a tool that a vendor adds later runs until its row exists.

### `upstream_model`

`upstream_model` is what the `modelmap` transform puts in `body.model`.

- If `upstream_model` is blank or absent, pathway sends the `model` of the caller unchanged. Every self-hosted row is like this, because Grove starts an engine under the Grove id.
- A realtime upgrade carries its model in the query string and has no body to rewrite. For it, the transform stage applies the same substitution to `?model=`.
- Access, routing, metering and `/v1/models` all use the id that the caller sent. Thus the rewrite cannot make a grant and a route disagree.

### Headers on a vendor hop

On a hop to a vendor, pathway does these things:

- It deletes the `Authorization` header of the client. It does not replace the header.
- It puts the key of the vendor in the header that the `dialect` of the row expects.
- It sets the `headers` of the row first, so the headers of the vendor type win.
- It verifies the certificate, whatever `upstream_tls_verify` says. Reason: the hop leaves the Grove network and carries the key of a different company.

| Front of the vendor | Header for the key |
|---|---|
| Anthropic-shaped front | `x-api-key`. On the front of Anthropic itself, pathway also sends `anthropic-version`. |
| OpenAI-compatible front | A Bearer token. |
| Anthropic front whose `vendor.Headers` says that it reads a Bearer token | A Bearer token. |

### `credentials` and key rotation

`credentials` is every key that Grove holds with the vendor. Each key has the id under which pathway counts it. The keys are in ring order.

- `internal_key` stays blank on a vendor row. An engine row or an ingress row keeps `internal_key`, which is the form for one key. `Keyring()` reads either form.
- `route` takes the keys in turn, with one cursor for each ring in this process.
- The ring of a vendor is the same on every model that the vendor serves. Thus its keys share the turn across models, and the requests draw evenly on the limits that the keys share.
- Two gateways each take even turns. They do not agree on whose turn it is.
- `key_selection` is carried so that a second strategy can be added later.
- A session still changes key between requests. Thus the prompt cache of a vendor is per credential, and per tenant inside one credential (`cachekey`).

### Retry after a key failure

After a key fails, the `retry` stage goes on round the ring from that key. It does this only for a failure of the key itself (`domain.Rotates`).

| Failure | Effect on the key |
|---|---|
| Rate limit | The key is spent. pathway tries each key once, then opens the rate-limited keys one more time, because a quota window can have moved. |
| Rejected key, exhausted account, or a model or a region that the key is refused | pathway retires the key for the rest of the request (`domain.Retires`). |

pathway reads the 4xx of a vendor row to its end (64 KiB) before it classes the failure. Reason: each of these failures can come under more than one status. Examples are the 429 `insufficient_quota` of OpenAI, the 400 "credit balance" of Anthropic, and a 404 `model_not_found`. pathway classes the failure on what the body says (`domain.FailureClass`). The classes are on the [access line](../../transport/http/middleware/README.md#correlation).

The answer to the client depends on how the ring ends:

| End of the ring | Answer to the client |
|---|---|
| The rate limits are exhausted a second time | The answer of the vendor, with its headers and body. |
| Every key is refused the model or the region | The answer of the vendor, with its headers and body. |
| A rejected key or an exhausted account that the ring cannot move off | The 502 of pathway: `api_error` `upstream unavailable`. |

The ring cannot move off a key in these cases:

- every key is refused
- the row has a single key
- the key is the key of an engine

pathway never gives such a refusal to the client (`domain.Exhausts`):

- The client gets the 502 and no one outside learns which refusal it was.
- The access line shows `failure_class="credential|quota"`, with the status of the vendor in `upstream_status`.
- The error log keeps the words of the vendor and the key id, on the `upstream failed` line. Every failure of an upstream writes this line.

Other rules:

- pathway retries nothing else. A 502 on one key is a 502 on the next key.
- An attempt that pathway holds back leaks nothing to the client.
- pathway bills the request once, for any number of attempts.
- `attempts` on the access line counts the dials.
- pathway counts every attempt once in `pk:<key id>`. See [Vendor key stats](#vendor-key-stats).

### Vendor key stats

- Key: `pk:<key id>`
- Type: hash
- TTL: none. pathway keeps the hash until Grove takes it.
- Written by: pathway, through the count script. Every attempt lands once.
- Read and deleted by: `GET /grove-admin/provider-keys?ids=a,b`

The hash holds what each vendor credential answered. Its fields are `requests`, `ok`, `rate_limited`, `unauthorized`, `unpaid`, `forbidden`, `rejected`, `failed`, `last_used` and `last_rate_limited`. `rejected` is the three fields before it together.

### `dialect`

`dialect` is the API shape that the row speaks: `openai` or `anthropic`. Nothing translates between the two. A request reaches only the rows that have the dialect of its surface. A vendor with both fronts is two rows.

| Row | Blank `dialect` |
|---|---|
| Self-hosted row | Means both dialects, because vLLM answers both natively. |
| Vendor row | Is malformed. The row serves nothing. |

### Paths that a vendor row serves

The surface check denies a vendor row by default.

`Serves` accepts more paths for an engine, because an engine answers on more than the OpenAI core (`/tokenize`, `/v1/rerank`). The paths of a vendor are a closed set that is already known. Thus `ServesRoute` holds a vendor row to the paths of its dialect:

| `dialect` | Paths |
|---|---|
| `openai` | `/v1/chat/completions` and `/v1/embeddings` |
| `anthropic` | `/v1/messages` |

- `ServesRoute` also holds a vendor row to what its model gives (`output_modalities`), as it does for an engine. pathway does not dial a chat model for embeddings, or an embedding model for chat.
- For any other path, pathway answers its own 404 at `routing.Pick`, above `meter`. It makes no round trip that would return the 404 of the vendor.
- The paths are one table: `vendorPaths` in `domain/dialect.go`, which maps a path to a dialect. To serve one more path, for example `/v1/responses` for `openai`, add a row there.

### Surface of a request

pathway does not read the surface from the path.

1. Each base (`/openai`, `/anthropic`) strips its prefix before the chain runs. Below the base, `/openai/v1/chat/completions` and `/anthropic/v1/messages` are both `/v1/…`.
2. As the base strips the prefix, it records the surface on the request (`respond.WithDialect`).
3. Everything below reads `respond.Dialect`: `routing.Request.Dialect`, the shape of the refusal, and the errors of the `proxy` package.

A request with no mark is OpenAI. This is the shape in which the root routes of the gateway answer. The root serves no dialect: a data path there gets a 404 that names the base where it belongs.

## Add a storage backend

1. Implement the interface in `repository/repository.go`.
2. Wire the implementation in `cmd/pathway/main.go`.

Nothing in `service/` knows which implementation it has.

For a second destination, for example a local SQLite archive of usage, write a decorator that holds two `repository.Usage` values. That is the whole change. The decorator returns the error of the primary and logs the error of the archive.

## Failure behavior

pathway refuses these pushes:

| Push | Answer |
|---|---|
| A `users` section | 400 that names the field. The policy is on the key record. |
| A `modality` field, or any other unknown field | Refused. See [Modalities](#modalities). |
| A model with vendor rows and self-hosted rows | 400. See [Vendor rows](#vendor-rows). |
| A `vendor` that the gateway does not know | 400. See [Vendor rows](#vendor-rows). |
| A name in `skip_quirks` that the gateway does not know | 400. See [`skip_quirks`](#skip_quirks). |
| A `budget_window` that this binary cannot gate | 400 for the whole push. See [Budget and spend](#budget-and-spend). |

## Constraints

- The key and field shapes in this file are the interface. If you change one, also change the Grove files `grove/pathway/snapshot.py`, `projection.py` and `usage.py`.
- Do not put a TTL on a record that Grove pushes. See [Redis keys](#redis-keys).
