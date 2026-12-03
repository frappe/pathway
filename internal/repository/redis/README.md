# repository/redis: Redis keys, fields and TTLs

## Purpose

This file describes what pathway keeps in Redis: every key, its fields and its TTL. Grove pushes state, pathway writes it to the store, and pathway never calls Grove. The key and field shapes are the interface between Grove and pathway. This file does not describe the admin endpoints that write the keys: see [service/provisioning](../../service/provisioning/README.md).

Main sections:

- [Layout](#layout)
- [Redis keys](#redis-keys)
- [Scripts and transactions](#scripts-and-transactions)
- [The records themselves](#the-records-themselves)
- [Add a storage backend](#add-a-storage-backend)
- [Failure behavior](#failure-behavior)
- [Validation](#validation)
- [Constraints](#constraints)

## Layout

| File | What it owns |
|---|---|
| `redis.go` | The connection (`New`, `Ping`, `Close`), `Store()`, the `onceScript` marker and `scanKeys`. |
| `identity.go` | `key:`, `team:` and `model_group:` records, the `spent:` fields and `adjust:` ids. |
| `limits.go` | The `lim:` rate limit counters. |
| `routes.go` | The `deploy:` route tables. |
| `runtime.go` | `sticky:`, `inflight:`, `health:`, `pk:` and `counted:`. |
| `state.go` | The state push and `grove:state_hash`. |
| `usage.go` | `usage:`, `drained:`, `drain:unacked` and `accrued:`. |

## Redis keys

| Key | Type and TTL | Written by |
|---|---|---|
| `key:<sha256(secret)>` | hash, no TTL | The state push, `keys` section. pathway writes the `spent:` fields. See [Key record](#key-record). |
| `team:<Grove Team>` | hash, no TTL | The state push, `teams` section. See [Team record](#team-record). |
| `model_group:<Model Group>` | hash, no TTL | The state push, `groups` section. See [Model group record](#model-group-record). |
| `deploy:<model>` | string that holds a JSON array of routes, no TTL | The state push, `routes` section. See [Route table](#route-table). |
| `grove:state_hash` | hash, no TTL | The state push. See [State hashes](#state-hashes). |
| `lim:team:<team>:<model>:<metric>:<window>:<bucket>`, `lim:key:<key prefix>:<metric>:<window>:<bucket>` | counter, kept for two windows | pathway. See [Rate limit counters](#rate-limit-counters). |
| `usage:<key prefix>:<YYYY-MM-DD>` | hash, no TTL, one for each key and each UTC day | pathway. See [Usage counters](#usage-counters). |
| `drained:<drain id>:<key prefix>:<YYYY-MM-DD>` | hash. No TTL until the acknowledgement, then `usage_retention`. | A usage drain renames a live counter to this key. See [Usage counters](#usage-counters). |
| `drain:unacked` | set of `<drain id>:<key prefix>:<YYYY-MM-DD>`, no TTL | It holds every counter that is set aside and not yet acknowledged. |
| `adjust:<id>` | string, 7 days | `POST /grove-admin/spend-adjust`. It holds the ids that are already applied. |
| `accrued:<request id>` | string, 7 days | The accrue script. It marks every request that already landed, so a request that is sent again lands nothing. |
| `sticky:<session>` | string. 30m for a session that the client names, `synthetic_session_ttl` for a synthetic session. | pathway. See [Session affinity](../../service/routing/README.md#session-affinity). |
| `inflight:<engine URL>` | sorted set, 30 minutes after the last claim | pathway. See [In-flight sets](#in-flight-sets). |
| `health:<engine URL>` | counter, 60s after the last failure | pathway. See [Passive ejection](../../service/routing/README.md#passive-ejection). |
| `pk:<key id>` | hash, kept until Grove takes it | pathway. `GET /grove-admin/provider-keys` reads and deletes it. See [Vendor key stats](#vendor-key-stats). |
| `counted:<attempt id>` | string, 1 minute | The count script. It marks every attempt that already landed in `pk:`, so an attempt that is sent again lands nothing. |

Nothing that Grove pushes has a TTL. The push is hash-gated: a record that expired would stay missing until its section changed. Only the keys that pathway owns expire. `TestPushedStateNeverExpires` checks this rule.

The endpoints `/grove-admin/keys`, `/grove-admin/groups` and `/grove-admin/routes` write the same `key:`, `model_group:` and `deploy:` records. See [service/provisioning](../../service/provisioning/README.md).

## Scripts and transactions

A write that must not be split is one Lua script or one `MULTI` transaction.

| Operation | Form | What is atomic |
|---|---|---|
| `Keys.Resolve` | script (`resolveScript`) | The read of the key, its team record and each of its groups. |
| `Usage.Accrue`, `Usage.Replay` | script (`accrueScript`) | The `accrued:` marker, the team stamp, the counters, the spend of the key, `key_spent` and `key_balance`. |
| `Keys.AdjustSpent` | script (`adjustScript`) | The check of the `adjust:` id, the move of the spend field and the write of the id. |
| `Limits.Admit` | script (`admitScript`) | The check of every counter and the count of the request. |
| `Limits.Debit` | script (`debitScript`) | The add of the tokens and the carry into the next window. |
| `Usage.Drain` | script for each bucket (`setAsideScript`) | The rename of one live counter and its entry in `drain:unacked`. |
| `Usage.Ack` | script (`ackScript`) | The removal from `drain:unacked` and the `EXPIRE` of each pair. |
| `ProviderKeys.Count` | script (`countScript`) | The `counted:` marker and every field of one attempt. |
| `ProviderKeys.Take` | `MULTI` | The read and the delete of every `pk:` hash. |
| `State.Apply` | `MULTI` | Every write, every delete and every hash of one push. |
| `Keys.Upsert` | `MULTI` for each key | The fields of one key record. |
| `InFlight.Claim` | `MULTI` | The `ZADD` and the `EXPIRE`. |
| `Health.RecordFailure` | `MULTI` | The `INCR` and the `EXPIRE`. |

`onceScript` puts a marker in front of a script: `SET <marker> 1 NX EX <ttl>`. If the marker is already there, the script writes nothing. The accrue script and the count script use it, because the Redis client sends a command again when it loses the reply.

`State.Apply` reads the ids that the store holds with `SCAN` before the transaction. Grove serializes the pushes, so nothing races these reads.

`resolveScript` and `accrueScript` read keys that are not in their `KEYS` list. Thus the store must be a single Redis, not a cluster.

## The records themselves

This listing shows the fields of each hash record:

```
key:<sha256(secret)>       status  team  prefix  group (comma list)  allow  deny  limited  log_payloads
                           geography  budget  budget_window  spent:<YYYY-MM>  spent:total  limits
                           key_limits  cap_message
team:<Grove Team>          limited  log_payloads  limits  key_limits  cap_message
model_group:<Model Group>  models
usage:<key prefix>:<day>   team
                           request_count  prompt_tokens  completion_tokens  total_tokens  cached_tokens
                           cache_write_tokens  cache_write_1h_tokens  audio_tokens  completion_audio_tokens
                           prompt_tokens_above_272k  cached_tokens_above_272k
                           cache_write_tokens_above_272k  completion_tokens_above_272k
                           audio_seconds
                           cost  key_spent  key_balance
                           p:<pricing id>:<priced counter>  p:<pricing id>:cost
pk:<key id>                requests  ok  rate_limited  unauthorized  unpaid  forbidden  rejected  failed
                           last_used  last_rate_limited
grove:state_hash           groups  routes  teams:<bucket>  keys:<bucket>
```

The `_above_272k` names are the derived counters of the counter table that Grove pushes today. pathway reads the names from the pushed table and holds none of them in code.

The subsections describe the records in this order:

- The key and its team: [Key record](#key-record), [Comma lists](#comma-lists), [Team policy on a key](#team-policy-on-a-key), [Budget and spend](#budget-and-spend).
- The other pushed hashes: [Team record](#team-record), [Model group record](#model-group-record), [State hashes](#state-hashes).
- Counters of pathway: [Rate limit counters](#rate-limit-counters), [Usage counters](#usage-counters), [In-flight sets](#in-flight-sets).
- Routes: [Route table](#route-table), [Modalities](#modalities), [Pricing](#pricing), [Vendor rows](#vendor-rows).
- Fields of a vendor row: [`skip_quirks`](#skip_quirks), [`denied_tools`](#denied_tools), [`upstream_model`](#upstream_model), [`dialect`](#dialect).
- Vendor hops: [Headers on a vendor hop](#headers-on-a-vendor-hop), [`credentials` and key rotation](#credentials-and-key-rotation), [Retry after a key failure](#retry-after-a-key-failure), [Vendor key stats](#vendor-key-stats).
- Paths: [Paths that a vendor row serves](#paths-that-a-vendor-row-serves), [Surface of a request](#surface-of-a-request).

### Key record

- Key: `key:<sha256(secret)>`. The id is the SHA-256 of the API secret, as hex.
- Type: hash
- TTL: none
- Written by: the state push, `keys` section. pathway writes only the `spent:` fields.

| Field | Written by | Meaning |
|---|---|---|
| `status` | Grove | pathway serves only an `active` key. See [admission](../../service/admission/README.md). |
| `team` | Grove | The Grove Team that the key bills to. See [Team policy on a key](#team-policy-on-a-key). |
| `prefix` | Grove | The name of the Grove API Key. It is in the name of the usage counters and of the `lim:key:` counters. |
| `group` | Grove | Every group that the key is in, as a comma list. See [Comma lists](#comma-lists). |
| `allow`, `deny` | Grove | Comma lists of models. See [Comma lists](#comma-lists). |
| `limited`, `log_payloads`, `cap_message`, `limits` | Grove | Team fields on the key record. See [Team policy on a key](#team-policy-on-a-key). |
| `key_limits` | Grove | Rate limit rows on the key itself. See [Team policy on a key](#team-policy-on-a-key). |
| `geography` | Grove | The geography pin of the key. Blank means that every gateway serves the key. See [Budget and spend](#budget-and-spend). |
| `budget` | Grove | The cap of the key, in nano-USD. See [Budget and spend](#budget-and-spend). |
| `budget_window` | Grove | `month`, blank or `total`. It selects the `spent:` field that the cap reads. |
| `spent:<YYYY-MM>` | pathway | The spend counter of this store for one UTC month, in nano-USD. |
| `spent:total` | pathway | The spend counter of a key whose `budget_window` is `total`, in nano-USD. |

A push writes every Grove field of the record, also the blank ones. `limited` and `log_payloads` are `1` or `0`. A push names no `spent:` field, so it never changes one.

Grove sends `key_hash`, `prefix`, `team`, `status`, `group`, `allow`, `deny`, `geography`, `budget` and `budget_window` for a key. It sends the other fields on the team record. Thus pathway stores `0` or blank for them on the key record.

### Comma lists

`group`, `allow`, `deny` and `models` are comma lists.

- A blank list parses to a map that answers false to everything. This is the fail-closed default.
- `group` holds every group that the key is in. A group name that contains a comma would split into two names, so Grove refuses such a name.

### Team policy on a key

`team` is the Grove Team that the key bills to. pathway uses it for these things:

- the team record that pathway applies to the key when it resolves the key
- the id of the `lim:team:` counters
- the `team` stamp on the usage counters
- the namespace of the cache salt and of the vendor cache key
- the `team` field of the payload log and of the access line

When the store holds a record for the team, pathway applies the team fields to the key (`KeyRecord.Under`):

| Field | Record | Behavior |
|---|---|---|
| `limits` | team | The rate limits of the team: the rows of its tier, as `metric:window:value[:model]`. pathway counts them under the team. |
| `key_limits` | team | The per-key rows of the team. No row names a model: pathway counts the rows under each key separately, with every model together. |
| `key_limits` | key | Rows on the key itself. They have priority over the per-key rows of the team while the key holds any. |
| `limits` | key | Rows on the key record. They have priority over the rows of the team while the key holds any. pathway counts them under the team. |
| `limited`, `log_payloads`, `cap_message` | key | pathway reads them only while the store holds no team record. |

A push that carries `limits` or `key_limits` that pathway cannot parse gets 400. A `key_limits` row that names a model gets 400.

`budget_window` is always on the key record. It names which `spent:` field of the key the cap reads. The accrual, the adjustment and the spend read all take the window from the record that holds the counter.

### Budget and spend

`budget` and `spent:<YYYY-MM>` are the credit gate.

- `budget` is the cap of the key, in nano-USD. An absent `budget` reads as 0, and pathway refuses the key.
- Grove checks a raised cap against the spend limit of the team. It does not check a team whose **Key Cap Window** is Total.
- `spent:<YYYY-MM>` is the counter of this store for the UTC month. Every request that pathway meters for a key that the store holds moves the field of the current month by its cost.
- A push never moves `spent:<YYYY-MM>`, because the push is an HSET of the fields that it names. Only `spend-adjust` corrects it.
- A new month is a field that is not yet written, and it reads as 0. Thus nothing resets and no job runs at midnight.
- The fields of earlier months stay. Nothing reads them.

`budget_window` selects the field:

| `budget_window` | Field | Behavior |
|---|---|---|
| `month` or blank | `spent:<YYYY-MM>` | As described above. |
| `total` | `spent:total` | pathway writes and reads every spend in this one field, which never resets. Thus a key with a cap for life, such as a trial key, stays spent. |

The accrue script and the adjust script read the window from the record. Thus if the spool replays a line after a push, the spend lands where the key now counts. If a push names a window that this binary cannot gate, pathway refuses the whole push with 400.

The balance of the key on this box is `budget − spent`. The accrue script writes the two figures on the usage counter as `key_spent` and `key_balance`. Grove does not read these two fields: it computes the spend of a team from its Usage Records.

pathway refuses a key in these cases:

- `spent >= budget`. The answer is 402 `key credits exhausted`. If the team has a `cap_message` and `limited` is not set, the 402 has that message.
- `limited` is set. The answer is 402 `key credits exhausted`, also when a `cap_message` exists.

The error type is `billing_error` on both surfaces. The `quota` stage refuses before pathway reads the body. The model lists and `GET /v1/key/balance` do not refuse an exhausted key.

`limited` is the **Suspended** flag of the Grove Team. Central sets it through the Grove API, or an operator sets it with **Suspend Keys**.

Grove pushes every key to every gateway. A gateway serves a key that is pinned by `geography` only if the gateway is in that geography. The gateways that share a store move the same counter, so the gate of the key is exact on that store. Stores do not share counters: if the gateways of a geography use more than one store, each store gates the key against the full cap.

### Team record

- Key: `team:<Grove Team>`
- Type: hash
- TTL: none
- Written by: the state push, `teams` section

| Field | Written by | Meaning |
|---|---|---|
| `limited` | Grove | The **Suspended** flag of the team, `1` or `0`. See [Budget and spend](#budget-and-spend). |
| `log_payloads` | Grove | The payload log flag for the keys of the team, `1` or `0`. |
| `limits` | Grove | The rate limits of the team. Grove fills it unless **Limits Count Per** of the tier is Key. |
| `key_limits` | Grove | The per-key rate limit rows of the team. Grove fills it when **Limits Count Per** of the tier is Key. |
| `cap_message` | Grove | The message of the 402 when the cap of a key is spent. |

A push writes all five fields, also the blank ones. pathway applies these fields to a key when it resolves the key. See [Team policy on a key](#team-policy-on-a-key).

### Model group record

- Key: `model_group:<Model Group>`
- Type: hash
- TTL: none
- Written by: the state push, `groups` section

| Field | Written by | Meaning |
|---|---|---|
| `models` | Grove | A comma list. See [Comma lists](#comma-lists). |

A group that the store does not hold reads as a group that grants nothing.

### State hashes

- Key: `grove:state_hash`
- Type: hash
- TTL: none
- Written by: the state push, in the same transaction as the records

| Field | Meaning |
|---|---|
| `groups` | The hash of the last `groups` section. |
| `routes` | The hash of the last `routes` section. |
| `teams:<bucket>` | The hash of one bucket of the `teams` section. |
| `keys:<bucket>` | The hash of one bucket of the `keys` section. |

Grove computes each hash and pathway stores it as sent. pathway never computes a hash. A bucket is the first two hex characters of the SHA-256 of the record id (`domain.BucketOf`), so there are 256 buckets. A bucket that a push carries with no records loses its field. See [State push](../../service/provisioning/README.md#state-push).

### Rate limit counters

- Key: `lim:team:<team>:<model>:<metric>:<window>:<bucket>` for a row of the team, `lim:key:<key prefix>:<metric>:<window>:<bucket>` for a per-key row
- Type: string that holds a count
- Written by: pathway (`admitScript`, `debitScript`)

| Part | Values |
|---|---|
| `<metric>` | `requests` or `total_tokens` |
| `<window>` | `1m`, `1h`, `1d` or `1M` |
| `<bucket>` | For `1M`, the UTC month as `YYYY-MM`. For the other windows, the Unix time divided by the seconds of the window. |

The TTL is two windows: 120 seconds, 2 hours, 2 days, or 62 days for `1M`. Each write sets it again. Every gateway on the store counts in the same keys. See [Rate limiting](../../service/admission/README.md#rate-limiting).

### Usage counters

| Key | Role |
|---|---|
| `usage:<key prefix>:<YYYY-MM-DD>` | The live counter. pathway keeps one hash for each key and each UTC day on which it served the key. |
| `drained:<drain id>:<key prefix>:<YYYY-MM-DD>` | A counter that is set aside. After the acknowledgement, pathway keeps it for `usage_retention`. |
| `drain:unacked` | A set of `<drain id>:<key prefix>:<YYYY-MM-DD>`. It holds every counter that is set aside and not yet acknowledged. |

A drain id is the UTC start time and 8 random hex characters, for example `20261203T101500Z-9f2c1a7b`. It contains no `:`.

pathway sets a live counter aside in two cases. In each case it renames the `usage:` hash to a `drained:` hash and adds the pair to `drain:unacked`.

- Grove calls `GET /grove-admin/usage`. See [Usage pull](../../service/provisioning/README.md#usage-pull).
- pathway counts the first request after the key moved to a different team. This rename uses a drain id that the box makes.

| Field | Written by | Meaning |
|---|---|---|
| `team` | pathway | The team that the key record named when pathway counted the requests. It is absent if the store does not hold the key, or if the key record names no team. |
| `key_spent` | pathway | The `spent:` field of the key after the last request, in nano-USD. Absent if the store does not hold the key. |
| `key_balance` | pathway | `budget − key_spent` after the last request. Absent if the store does not hold the key. |
| Every other field in the listing | pathway | The counters of the metering service. See [metering](../../service/metering/README.md). |

A `drained:` hash keeps the `team` of the live counter. The acknowledgement keeps a `drained:` hash for at least 1 second.

### In-flight sets

- Key: `inflight:<engine URL>`
- Type: sorted set. A member is a request id. The score is the Unix time of the claim.
- Written by: pathway, when it picks an engine or an ingress. It never writes this key for the URL of a vendor.

A release removes the member. Each read first removes the members that are older than 15 minutes, so a release that is lost does not count forever. Each claim sets the TTL of the set to 30 minutes.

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
  "pricing":      {
    "id": "mp-a1",
    "rates": {"prompt_tokens": 3000000000, "completion_tokens": 15000000000},
    "counters": [{"name": "prompt_tokens", "divisor": 1000000}, {"name": "completion_tokens", "divisor": 1000000}]
  }
}]
```

A row is one of two types. A vendor row has `kind: "provider"`, and pathway dials a vendor for it. Every other row is a self-hosted row: pathway dials an engine or an ingress for it.

| Field | Meaning |
|---|---|
| `engine_url` | A base URL. pathway appends the path that the client asked for. pathway does not pick a row whose `engine_url` is empty. |
| `internal_key` | The single key of an engine row or an ingress row. See [`credentials` and key rotation](#credentials-and-key-rotation). |
| `healthy`, `region`, `capacity` | Inputs to the pick of a row. See [routing](../../service/routing/README.md). A `capacity` of 0 means no cap. |
| `deployment`, `server` | The placement and the box of the row, for the access line. Blank on a vendor row. See `Route` in `internal/domain/route.go`. |
| `kind` | `direct`, `ingress` or `provider`. An empty `kind` means `direct`. |
| `input_modalities`, `output_modalities` | What the model takes and what it gives. See [Modalities](#modalities). |
| `pricing` | The Model Pricing in force. See [Pricing](#pricing). |

pathway computes the in-flight count of a row. A push cannot carry it: `Route.InFlight` has no JSON name.

### Modalities

`input_modalities` and `output_modalities` are what the model takes and what it gives, for example `["text","image"]` and `["text"]`. Grove stamps them on every row of the model.

The outputs are the path gate:

| Path | Output that the model must give |
|---|---|
| `/v1/chat/completions` and `/v1/messages` | `text` |
| `/v1/embeddings` | `embeddings` |
| `/v1/audio/transcriptions` and `/v1/audio/translations` | `transcription` |

- If the model does not give the output, pathway answers its own 404 `<model> does not serve <path>` before it dials an upstream.
- This gate refuses no other path.
- pathway reads the inputs only for a fallback model. It passes over a fallback model that lacks what the request carries. See [Fallback models](../../service/routing/README.md#fallback-models).
- A row that declares no modalities is unrestricted, and pathway does not check it.
- pathway refuses a push that carries a `modality` field, as it refuses any unknown field.

### Pricing

`pricing` is the Model Pricing in force. Grove stamps it on every row of the model.

| Field | Meaning |
|---|---|
| `id` | The id of the pricing. pathway tags the counters that it priced with it (`p:<id>:<counter>`). |
| `rates` | The sell price for each counter, in nano-USD for each `divisor` units. Grove sends a price for each Mtok of a token counter and for each request of `request_count`. |
| `counters` | The counter table: `name`, `divisor`, `part_of`, `base` and `min_prompt_tokens` for each row. See [metering](../../service/metering/README.md). |

- A gateway serves a row only if its `pricing` has an `id` and at least one row in `counters`. A pricing whose rates are all 0 is a pricing: the model is free.
- If a model has no such row, pathway answers 503 `model unavailable` and leaves the model out of the model lists.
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

A vendor row also needs `pricing`, as every row does.

| Field | Meaning |
|---|---|
| `credentials` | Every key that Grove holds with the vendor. See [`credentials` and key rotation](#credentials-and-key-rotation). |
| `key_selection` | pathway stores it and does not read it. Round robin is the only strategy. |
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

Grove does not send `skip_quirks` at this time. pathway applies it when a push carries it.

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

1. `route` reads every `tools[].type` and every top-level field from the body that the client sent.
2. `route` drops each row that denies one of them.
3. If no row of the model is left, pathway answers 400 `<model> does not run <name>` in the envelope of the surface.

The refusal comes before any dial and above `meter`, so pathway bills nothing.

- A row that denies nothing runs everything. Every self-hosted row is such a row.
- pathway passes over a fallback model whose rows deny the tool, as it does for one that lacks an input.
- To let a tool through after it has a price, delete its Denied Tool row.
- The list is a deny list. Thus a tool that a vendor adds later runs until its row exists.

### `upstream_model`

`upstream_model` is what the `modelmap` transform puts in `body.model`.

- If `upstream_model` is blank or absent, pathway sends the `model` of the caller unchanged.
- Grove sends a blank `upstream_model` for a self-hosted row, because it starts an engine under the Grove id. The exception is a Model that sets `upstream_model_id`: Grove sends that value.
- For a vendor row, Grove sends the `upstream_model_id` of the Model, or its bare model id.
- A realtime upgrade carries its model in the query string and has no body to rewrite. For it, the transform stage applies the same substitution to `?model=`.
- Access, routing, metering and the model lists all use the id that the caller sent. Thus the rewrite cannot make a grant and a route disagree.

### Headers on a vendor hop

On a hop to a vendor, pathway does these things:

- It deletes the `Authorization` and `x-api-key` headers of the client, so the key of the client never reaches the vendor.
- It deletes `X-Request-Id`. The request id of pathway stays inside the Grove network.
- It sets the `headers` of the row first, so the headers of the vendor type win.
- It puts the key of the vendor in the header that the vendor type names for the `dialect` of the row. A blank secret sends no credential header.
- It verifies the certificate, whatever `upstream_tls_verify` says. Reason: the hop leaves the Grove network and carries the key of a different company.

| Front of the vendor | Header for the key |
|---|---|
| Anthropic-shaped front | `x-api-key`. On the front of Anthropic itself, pathway also sends `anthropic-version: 2023-06-01`. |
| OpenAI-compatible front | `Authorization: Bearer <key>`. |
| Anthropic-shaped front of Baseten | `Authorization: Bearer <key>`. Its `Headers` method says that it reads a Bearer token on both fronts. |

### `credentials` and key rotation

`credentials` is every key that Grove holds with the vendor. Each key has the id under which pathway counts it. The keys are in ring order.

- `internal_key` stays blank on a vendor row. An engine row or an ingress row keeps `internal_key`, which is the form for one key. `Keyring()` reads either form.
- `route` takes the keys in turn, with one cursor for each ring in this process. A ring is named by its key ids in order.
- Grove sends the same ring on every model that the vendor serves. Thus its keys share the turn across models, and the requests draw evenly on the limits that the keys share.
- Two gateways each take even turns. They do not agree on whose turn it is.
- pathway does not read `key_selection`.
- A session still changes key between requests. Thus the prompt cache of a vendor is per credential, and per tenant inside one credential when `cachekey` runs.

### Retry after a key failure

After a key fails, the `retry` stage goes on round the ring from that key. It does this only when all of these are true:

- The failure is a failure of the key itself (`domain.Rotates`).
- The row has more than one key.
- The request has a JSON body. pathway cannot replay an upgrade or a multipart body.
- The client is still connected.

| Failure | Effect on the key |
|---|---|
| Rate limit | The key is spent. pathway tries each key once, then opens the rate-limited keys one more time, because a quota window can have moved. |
| Rejected key, exhausted account, or a model or a region that the key is refused | pathway retires the key for the rest of the request (`domain.Retires`). |

pathway reads the 4xx of a vendor row to its end, up to 64 KiB, before it classes the failure. Reason: each of these failures can come under more than one status. Examples are the 429 `insufficient_quota` of OpenAI, the 400 "credit balance" of Anthropic, and a 404 `model_not_found`. pathway classes the failure on what the body says (`domain.FailureClass`). The classes are on the [access line](../../transport/http/middleware/README.md#correlation).

The answer to the client depends on how the ring ends:

| End of the ring | Answer to the client |
|---|---|
| The rate limits are exhausted a second time | The status and the body of the vendor. |
| Every key is refused the model or the region | The status and the body of the vendor. |
| A rejected key or an exhausted account that the ring cannot move off | The 502 of pathway: `api_error` `upstream unavailable`. |

The ring cannot move off a key in these cases:

- every key is refused
- the row has a single key
- the key is the key of an engine
- pathway cannot replay the request

pathway never gives such a refusal to the client (`domain.Exhausts`):

- The client gets the 502 and no one outside learns which refusal it was.
- The access line shows `failure_class` as `credential` or `quota`, with the status of the vendor in `upstream_status`.
- The error log keeps the first 512 bytes of the answer and the key id, on the `upstream failed` line. pathway writes this line for every answer of an upstream with a status of 400 or more, except a `caller_fault`.

Other rules:

- pathway retries nothing else on a different key. A 502 on one key is a 502 on the next key.
- An attempt that pathway holds back leaks nothing to the client.
- pathway bills the request once, for any number of attempts.
- `attempts` on the access line counts the dials.
- pathway counts an attempt once in `pk:<key id>`. See [Vendor key stats](#vendor-key-stats).

### Vendor key stats

- Key: `pk:<key id>`
- Type: hash
- TTL: none. pathway keeps the hash until Grove takes it.
- Written by: pathway, through the count script. An attempt lands once.
- Read and deleted by: `GET /grove-admin/provider-keys?ids=a,b`

The hash holds what each vendor credential answered.

| Field | Counts |
|---|---|
| `requests` | Every attempt. |
| `ok` | A status from 200 to 499 that is not 401, 402, 403 or 429. |
| `rate_limited` | 429. |
| `unauthorized`, `unpaid`, `forbidden` | 401, 402 and 403. |
| `rejected` | The three fields before it together. |
| `failed` | A 5xx, a hop with no status, or a good answer that the upstream began and did not finish. |
| `last_used`, `last_rate_limited` | Unix seconds of the last attempt and of the last 429. |

pathway counts an attempt under the status that its failure class means (`domain.CountedStatus`). For example, an exhausted account under a 429 or a 400 counts as `unpaid`. pathway does not count these attempts:

- an attempt with a blank key id, which is the one key of an engine row
- an attempt that the client left before any answer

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

1. Implement the ten interfaces in `repository/repository.go` and a `Ping` function. Return them as one `repository.Store`.
2. Run the contract in `repository/storetest` against the implementation, as `contract_live_test.go` does for Redis.
3. Wire the implementation in `cmd/pathway/main.go`.

Nothing in `service/` knows which implementation it has. `repository/memory` is a second implementation, for tests only.

For a second destination, for example a local SQLite archive of usage, a decorator that holds two `repository.Usage` values is the whole change. The decorator returns the error of the primary and logs the error of the archive.

## Failure behavior

pathway refuses these pushes:

| Push | Answer |
|---|---|
| A `users` section | 400 that names the field. The policy is on the key record. |
| A `modality` field, or any other unknown field | 400 that names the field. See [Modalities](#modalities). |
| A model with vendor rows and self-hosted rows | 400. See [Vendor rows](#vendor-rows). |
| A `vendor` that the gateway does not know | 400. See [Vendor rows](#vendor-rows). |
| A name in `skip_quirks` that the gateway does not know | 400. See [`skip_quirks`](#skip_quirks). |
| A `budget_window` that this binary cannot gate | 400 for the whole push. See [Budget and spend](#budget-and-spend). |
| `limits` or `key_limits` that this binary cannot parse | 400 for the whole push. See [Team policy on a key](#team-policy-on-a-key). |

If the store does not answer, each caller decides:

| Call | Result |
|---|---|
| The `Ping` at startup | The process stops. |
| `Ping` from `/healthz` | 503 `store unreachable`. |
| `Keys.Resolve`, `Groups.Get` | 503 `key store error` or `group store error`. |
| `Limits.Admit` | 503 `limit store error`. |
| `Routes.Get` on a gateway | 503 `model unavailable`. |
| `InFlight.PickState`, `InFlight.Counts` | A warning. pathway picks without the counts, the pin and the failure counts. |
| `Sessions.Pin`, `InFlight.Claim`, `InFlight.Release` | A warning. The request goes on. |
| `Usage.Accrue` | An error line. On a gateway, pathway writes the accrual to [the spool](../../service/metering/README.md#the-spool). |
| `Limits.Debit`, `Health` writes, `ProviderKeys.Count` | A log line. pathway does not retry. |
| `State.Apply`, `State.Hashes`, usage drain and acknowledgement | 500 to Grove. Grove tries again at its next run. |

If a stored `limits` or `key_limits` field does not parse, `Keys.Resolve` fails and the key gets 503 `key store error`. pathway does not serve such a key without its limits.

## Validation

- `go test ./...` runs the store contract against `repository/memory`. It needs no Redis.
- The tests of this package that touch Redis have the build tag `live`. They flush the database that they use, so give them a Redis that holds nothing else.

```sh
redis-server --port 6390 &
go test -tags live ./internal/repository/redis/ -redis localhost:6390
```

If no Redis answers at the address, the live tests skip.

## Constraints

- The key and field shapes in this file are the interface. If you change one, also change the Grove files that write or read it: `snapshot.py`, `routes.py`, `projection.py`, `usage.py` and `key_stats.py` in `grove/pathway/`.
- Do not put a TTL on a record that Grove pushes. See [Redis keys](#redis-keys).
- Keep the store a single Redis. See [Scripts and transactions](#scripts-and-transactions).
