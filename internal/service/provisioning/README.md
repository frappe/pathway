# service/provisioning: the admin API that Grove calls

## Purpose

This package is the interface between Grove (the control plane) and pathway. Grove pushes state to pathway and pulls usage from it through the endpoints under `/grove-admin`. pathway writes the pushed state to its store and never calls Grove. This file does not describe the Redis keys: see [repository/redis](../../repository/redis/README.md) for what each key holds.

Main sections:

- [Layout](#layout)
- [Endpoints](#endpoints)
- [Rules for every endpoint](#rules-for-every-endpoint)
- [State push](#state-push)
- [Usage pull](#usage-pull)
- [Other endpoints](#other-endpoints)
- [Failure behavior](#failure-behavior)
- [Constraints](#constraints)

## Layout

| File | What it owns |
|---|---|
| `provisioning.go` | The service: the checks on a push, the calls to the store, and the time of the last push. |
| `provisioning_test.go`, `state_test.go` | The tests. |

The HTTP handlers and the body shapes are in `internal/transport/http/admin.go`. The store side of the state push is in `internal/repository/redis/state.go`.

## Endpoints

| Method and path | Purpose |
|---|---|
| `POST /grove-admin/state` | Grove pushes the desired state. See [State push](#state-push). |
| `GET /grove-admin/state-hash` | Grove reads the hashes of the state that the box holds. See [details](#get-grove-adminstate-hash). |
| `GET /grove-admin/usage[?keys=p1,p2]` | Grove pulls usage. pathway sets the live counters aside in a usage drain. See [Usage pull](#usage-pull). |
| `POST /grove-admin/usage/ack` | Grove acknowledges the usage that it recorded. See [Usage pull](#usage-pull). |
| `GET /grove-admin/in-flight` | Grove reads the maintenance flag and the number of running requests. See [details](#get-grove-adminin-flight). |
| `GET /grove-admin/spent?ids=a,b` | Grove reads the spend of keys for a cap check. See [details](#get-grove-adminspent). |
| `GET /grove-admin/provider-keys?ids=a,b` | Grove takes the stats of vendor credentials. See [details](#get-grove-adminprovider-keys). |
| `POST /grove-admin/spend-adjust` | Grove corrects the spend of one key. See [details](#post-grove-adminspend-adjust). |

An ingress serves only `/grove-admin/state`, `/grove-admin/state-hash`, `/grove-admin/in-flight` and `/grove-admin/routes`. Grove pushes only the `routes` section to an ingress.

pathway also serves `/grove-admin/keys`, `/grove-admin/groups` and `/grove-admin/routes`. Grove does not call them. See [Endpoints for one section](#endpoints-for-one-section).

pathway checks the method only for `POST /grove-admin/usage/ack` and `POST /grove-admin/spend-adjust`. The other endpoints answer every method.

## Rules for every endpoint

### Authentication

- Every admin endpoint needs the header `X-Grove-Admin-Token`. pathway compares the token in constant time. A missing or wrong token gets 403 `forbidden`.
- pathway does not start if `GROVE_ADMIN_TOKEN` is empty.
- pathway does not serve the admin endpoints on `GROVE_PUBLIC_HOST`, when that name is set and is not `GROVE_SELF_HOST`. Reason: a push must reach one gateway, and the public name reaches all gateways.
- pathway serves the admin endpoints on `GROVE_SELF_HOST` and on a request with any other host name, for example the IP address of the box.

### Strict decoding

pathway decodes every admin body strictly. If the body has a field that this binary does not know, these things occur:

- pathway returns 400 and names the field in the body of the answer, for example `bad body: json: unknown field "credentials"`.
- pathway stores nothing and writes no hash.
- The Pathway Sync row in Grove shows `HTTP 400` and the payload that Grove sent. Grove does not keep the body of the answer, so the row does not name the field.
- The next projection run pushes again.

The alternative is to keep the record without the field, under the hash of the full payload. That is a difference that no later push would find. See [Constraints](#constraints) for the result of this rule.

### Error answers

| Status | Meaning |
|---|---|
| 400 | pathway refused the body. The answer is plain text that starts with `bad body:`. |
| 403 | The token is missing or wrong. |
| 404 | `spend-adjust` named a key that this store does not hold. |
| 500 | The store or the spool returned an error. |
| 503 | The store returned an error to one of the [endpoints for one section](#endpoints-for-one-section). |

## State push

The contract is `plan_agent_state_sync.md` in the infer-plat tree.

### `POST /grove-admin/state`

Request: the desired state, whole for each section. The body holds any subset of four sections: `groups`, `teams`, `keys` and `routes`. Each section, or each bucket of `teams` and `keys`, carries a hash that Grove computed. pathway stores the hash and never computes it.

```json
{
  "groups": {"hash": "<sha256>", "records": [{"name": "g1", "models": "model-a,model-b"}]},
  "teams": {"buckets": {"a0": {"hash": "<sha256>", "records": [{"team": "t1", "limited": false, "log_payloads": false, "limits": "", "key_limits": "", "cap_message": ""}]}}},
  "keys": {"buckets": {"3f": {"hash": "<sha256>", "records": [{"key_hash": "<sha256 of the secret>", "prefix": "k1", "team": "t1", "status": "active", "group": "g1", "allow": "", "deny": "", "geography": "in", "budget": 5000000000, "budget_window": "month"}]}}},
  "routes": {"hash": "<sha256>", "table": {"model-a": [{"engine_url": "https://10.0.0.9/e/md-00007", "internal_key": "<key>", "healthy": true, "capacity": 64, "deployment": "MD-00007", "server": "INF-1", "kind": "direct", "pricing": {"id": "mp-a1", "rates": {"prompt_tokens": 3000000000}, "counters": [{"name": "prompt_tokens", "divisor": 1000000}]}}]}}
}
```

For the fields of each record, see [The records themselves](../../repository/redis/README.md#the-records-themselves). For a route row, see [Route table](../../repository/redis/README.md#route-table).

Checks: pathway refuses the whole push with 400 in these cases, and stores nothing:

| Case | Answer |
|---|---|
| A field that this binary does not know | `bad body: json: unknown field "<field>"` |
| A `limits` or `key_limits` value that pathway cannot read | `bad body: key <prefix>: <error>` or `bad body: team <team>: <error>` |
| A `budget_window` that is not blank, `month` or `total` | `bad body: key <prefix>: budget_window "<value>" is not month or total` |
| A model with vendor rows and rows of our own | `bad body: <model> mixes vendor and self-hosted rows` |
| A vendor row whose `vendor` this binary does not know | `bad body: <model> names a vendor this gateway does not know: <vendor>` |
| A row whose `skip_quirks` has a name that this binary does not know | `bad body: <model> skips a quirk this gateway does not know: <name>` |

For the last three cases, pathway also writes a warning with the model to its log.

Effect: pathway applies the whole body in one Redis MULTI:

1. It writes every record that the body names. A group, a team or a key is one HSET. The route table of a model is one SET of `deploy:<model>`.
2. It deletes every record in a pushed section that the body does not name (DEL). For `teams` and `keys`, it deletes only records in the buckets that the body carries.
3. It stores the hashes in `grove:state_hash`.

These rules also apply:

- A section that the body does not carry stays as it is.
- A record with a blank id is ignored. A model with an empty route table is deleted.
- The HSET of a key writes the pushed fields only. Thus the `spent:` fields of the key stay.
- The push deletes only keys under `model_group:`, `team:`, `key:` and `deploy:`. The usage, sticky, inflight and health keys belong to pathway, and a push never deletes them.

Response: `{"counts": {"groups": n, "teams": n, "keys": n, "routes": n}}`, the number of records that pathway wrote in each section. If Redis returns an error, pathway answers 500 `state store error` and stores nothing. Thus the hashes never claim state that did not arrive.

### Buckets

The `teams` and `keys` sections are split into 256 buckets. The bucket of a record is the first two hex characters of `sha256(id)` (`domain.BucketOf`), and Grove uses the same rule. The id of a key is its `key_hash`. The id of a team is its name.

- Each bucket has its own hash, in the field `teams:<bucket>` or `keys:<bucket>` of `grove:state_hash`. Thus one new key or one suspended team causes a push of one bucket, not of every record.
- If a bucket has no record left, Grove pushes it with an empty `records` list. pathway deletes the records of the bucket and removes its hash.

### `GET /grove-admin/state-hash`

Response: `{"hashes": {...}, "pushed_at": "...", "contact_at": "..."}`. `hashes` is the map that is stored in `grove:state_hash`. It is `{}` on a new or wiped store. The two timestamps are for an operator, in RFC 3339 format and in UTC.

| Field | Meaning |
|---|---|
| `pushed_at` | When pathway last stored a state push, or a call to `/grove-admin/keys` or `/grove-admin/groups`. A call to `/grove-admin/routes` does not count. |
| `contact_at` | When Grove last called any admin endpoint with the correct token. This call counts too. |

- Each timestamp is absent until its event occurs after the process starts.
- The timestamps are in memory, not in the store. A new process knows nothing until the next projection run.
- Grove compares the stored hashes, so pathway stores nothing else with them.
- `contact_at` is the liveness signal, because a quiet fleet gets no push for hours. `/healthz` gives it as `X-Grove-Contact-Age`, in seconds.

### Push sequence

1. Every minute, the projection run of Grove calls `GET /grove-admin/state-hash` on each box.
2. Grove compares the answer with the hashes that it computed. For `teams` and `keys`, a scheduled run computes only the buckets that a save changed since the last run in sync.
3. Grove pushes only the sections and buckets that differ. A box that is in sync costs one GET.
4. pathway applies the push and stores the new hashes in one transaction.

Gateways that share a store are one target. Grove pushes to the first writer of the store that accepts the push.

## Usage pull

A usage pull has two calls. `GET /grove-admin/usage` sets the live counters aside and returns them. `POST /grove-admin/usage/ack` confirms what Grove recorded. Grove pulls every hour. Only a gateway serves these endpoints.

### `GET /grove-admin/usage`

Request: `GET /grove-admin/usage[?keys=p1,p2]`. With `keys`, the call covers only the listed key prefixes.

Response: `{"drains": {"<drain id>": {"<prefix>": {"<YYYY-MM-DD>": hash}}}}`. If no counter is live and no counter waits, the answer is `{"drains": {}}`. The answer also carries `dead` and `spool`: see [Dead lines of the spool](#dead-lines-of-the-spool).

Effect: pathway sets the live counters aside under a new drain id. These are all the live counters, or only those of the listed prefixes. The call deletes nothing.

A drain id is the UTC time of the call and a random suffix, for example `20261203T101500Z-9f3a1c2e`.

A live counter holds the usage of one key for one UTC day. The day is the day on which this box served the requests. It comes from the clock that names the `spent:<month>` field of the key. Thus the day and the month that Grove records are those of this store.

If the day is `""`, the counter has no day. Grove records such a counter on the day on which its usage drain started, which Grove reads from the drain id.

### `POST /grove-admin/usage/ack`

Request: `POST /grove-admin/usage/ack {"acks": {"<drain id>": {"<prefix>": ["<day>", ...]}}, "dead": ["<request id>", ...]}`. `acks` names the counters that Grove recorded. `dead` names the dead lines that Grove recorded.

Response: `{"ok": true, "count": n}`. `count` is the number of counters and dead lines that the call removed.

Effect: pathway removes the named counters from `drain:unacked` and sets them to expire after `usage_retention` (default three days). If a named counter does not wait, the call changes nothing for it.

### Usage drain and acknowledge sequence

1. Grove calls `GET /grove-admin/usage`, with or without `keys`.
2. pathway finds the live counters with one SCAN, with `keys` or without.
3. pathway renames each live `usage:<prefix>:<day>` to `drained:<id>:<prefix>:<day>` under a new drain id, and adds it to `drain:unacked`.
4. pathway answers every pair that is still in `drain:unacked`, including the pairs of earlier usage drains. With `keys`, it answers only the listed prefixes.
5. Grove records the usage.
6. Grove calls `POST /grove-admin/usage/ack` with the counters that it recorded.
7. pathway removes those counters from `drain:unacked` and keeps them for `usage_retention`.

One Lua call for each counter does the rename and the add of step 3. Thus a request that pathway meters during the usage drain lands completely in the drained counter or completely on a new live counter.

### Counters that Grove does not acknowledge

- If Grove never acknowledges a counter, pathway answers it again on every usage pull, under its own drain id. The other counters are not affected.
- Thus if Grove fails to record one team, no usage is lost and no other team waits.
- If Grove recorded a counter but the acknowledgement was lost, Grove finds the duplicate by the (drain id, prefix, day) triple.
- Grove acknowledges the counter of a key that it does not hold, and records nothing for it.

### Dead lines of the spool

The usage pull gives Grove the dead lines of [the spool](../metering/README.md#the-spool). `GET /grove-admin/usage` also answers these fields:

| Field | Content |
|---|---|
| `"dead": [{"id", "line", "error"}]` | The dead lines. `id` is the request id. |
| `"spool": {"depth", "replayed", "dropped", "dead"}` | `depth` is the number of lines that wait now. The other fields are counts since the process started. |

Grove records each dead line as usage, or keeps it as a Stuck Usage row when it cannot read the line. Then Grove names the line in the acknowledgement, in `"dead"`. pathway then removes the line from the dead file.

## Other endpoints

### `GET /grove-admin/in-flight`

This endpoint is read-only. A gateway and an ingress both serve it.

Response: `{"maintenance": bool, "in_flight": n}`. `maintenance` is the `maintenance` value of the config file. `in_flight` counts the data requests that are past the `drain` stage. A realtime session counts until it closes.

### `GET /grove-admin/spent`

Request: `GET /grove-admin/spent?ids=a,b`. Each id is the `key_hash` under which Grove pushed the key.

Response: `{"<id>": nano-USD}`. The value is the spend of the key this month on this store. A key that this store does not hold is absent from the answer. A key with no spend has 0.

Effect: none. pathway reads the counter that the cap is gated on in one pipelined read. The counter is `spent:<YYYY-MM>` on `key:<id>`, or `spent:total` for a key whose `budget_window` is `total`. The call does not touch the usage drains. Grove makes a cap check on this figure.

### `GET /grove-admin/provider-keys`

Request: `GET /grove-admin/provider-keys?ids=a,b`. Grove calls it every 6 hours.

Response: `{id: {requests, ok, rate_limited, unauthorized, unpaid, forbidden, rejected, failed, last_used, last_rate_limited}}` for each vendor credential, since the last call. An id that pathway never dialed has zeros. With no `ids`, the answer is `{}`.

Effect: pathway deletes each `pk:<key id>` in the same transaction as the read. Thus the next call starts from zero.

### `POST /grove-admin/spend-adjust`

Request: `POST /grove-admin/spend-adjust {"key", "delta", "id"}`. `key` is the record id (sha256 hex). `delta` is in nano-USD and can be negative. `id` names the adjustment. Grove sends the pending adjustments of a store in the projection run, after the state push.

Effect: pathway adds `delta` to the `spent:<YYYY-MM>` of one key for the current month on this store. It does this once for each `id`. For a key whose `budget_window` is `total`, pathway corrects `spent:total` instead. pathway remembers an `id` for 7 days (`adjust:<id>`).

Response:

| Case | Answer |
|---|---|
| The first call with an `id` | `{"spent": <new spend>, "applied": true}` |
| A retry with an `id` that is already applied | `{"spent": <current spend>, "applied": false}`. Nothing moves. |
| A blank `key` or `id` | 400 `key and id are required` |
| A key that this store does not hold | 404 `no such key on this store`. pathway creates no record. |

### Endpoints for one section

These endpoints write one section and do not write `grove:state_hash`. Grove uses the state push.

| Path | Body | Effect |
|---|---|---|
| `/grove-admin/keys`, method `DELETE` | `{"ids": ["<key_hash>"]}` | pathway deletes the named keys. |
| `/grove-admin/keys`, any other method | `{"keys": [<key record>]}` | pathway writes the named keys and deletes nothing. |
| `/grove-admin/groups` | `{"groups": [{"name", "models"}]}` | pathway writes the named groups and deletes nothing. |
| `/grove-admin/routes` | `{"routes": {"<model>": [<row>]}, "prune": bool}` | pathway replaces the table of each named model. See below. |

For `/grove-admin/routes`:

- An empty list deletes the table of that model.
- With `"prune": true`, pathway also deletes the table of every model that the body does not name.
- The call makes the same checks on the rows as the state push.
- The call is not one transaction: pathway writes each model in turn.
- The answer is `{"ok": true, "models": n, "pruned": n}`. The other two endpoints answer `{"ok": true, "count": n}`.

## Failure behavior

| Event | Result |
|---|---|
| Redis returns an error during a state push | pathway answers 500 and stores no part of the push. See [`POST /grove-admin/state`](#post-grove-adminstate). |
| An admin body has an unknown field | pathway answers 400 and stores nothing. See [Strict decoding](#strict-decoding). |
| The store is wiped | See [A wiped store](#a-wiped-store). |
| Grove does not acknowledge a counter | pathway answers the counter again on every usage pull. See [Counters that Grove does not acknowledge](#counters-that-grove-does-not-acknowledge). |
| A pull of `provider-keys` does not land | The counts are lost. These are stats, not usage. |
| Redis returns an error during a usage pull or an acknowledgement | pathway answers 500 `usage store error`. Counters that are already set aside wait for the next pull. |

### A wiped store

A wiped store has no hashes. Grove reads this as a difference in every section. The next projection run builds the full state again. This is the only repair procedure, and no other is necessary.

## Constraints

- The request and response shapes in this file are the interface. If you change one, also change the Grove files `grove/pathway/snapshot.py`, `projection.py`, `usage.py` and `key_stats.py`.
- Put a new route field in the binary before Grove pushes it. An older binary refuses the whole push with 400. See [Strict decoding](#strict-decoding).
- Put a new vendor type or quirk name in the binary before Grove pushes a row that names it. See the checks of [`POST /grove-admin/state`](#post-grove-adminstate).
