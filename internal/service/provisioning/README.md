# service/provisioning: the admin API that Grove calls

## Purpose

This package is the interface between Grove (the control plane) and pathway. Grove pushes state to pathway and pulls usage from it through the endpoints under `/grove-admin`. pathway writes the pushed state to its store and never calls Grove. This file does not describe the Redis keys: see [repository/redis](../../repository/redis/README.md) for what each key holds.

Main sections:

- [Endpoints](#endpoints)
- [Rules for every endpoint](#rules-for-every-endpoint)
- [State push](#state-push)
- [Usage pull](#usage-pull)
- [Other endpoints](#other-endpoints)
- [Failure behavior](#failure-behavior)
- [Constraints](#constraints)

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

A gateway and an ingress both serve `POST /grove-admin/state` and `GET /grove-admin/state-hash`. An ingress gets only the routes section.

pathway also serves the per-section `PUT`/`DELETE` endpoints: `/grove-admin/keys`, `/grove-admin/groups` and `/grove-admin/routes`. Grove uses the state push.

## Rules for every endpoint

### Authentication

- Every admin endpoint needs the header `X-Grove-Admin-Token`. pathway compares the token in constant time.
- pathway serves the admin endpoints on `GROVE_SELF_HOST` only. Reason: a push must reach one gateway, and the public name reaches all gateways.

### Strict decoding

pathway decodes every admin body strictly. If the body has a field that this binary does not know, these things occur:

- pathway returns 400 and names the field, for example `bad body: json: unknown field "credentials"`.
- pathway stores nothing and writes no hash.
- The Pathway Sync row in Grove shows which field it is.
- The next projection run pushes again.

The alternative is to keep the record without the field, under the hash of the full payload. That is a difference that no later push would find. See [Constraints](#constraints) for the result of this rule.

## State push

The contract is `plan_agent_state_sync.md` in the infer-plat tree.

### `POST /grove-admin/state`

Request: the desired state, whole. The body holds any subset of four sections: groups, teams, keys and routes. Each section carries a hash that Grove computed.

Effect: pathway applies the whole body in one Redis MULTI:

1. It writes every record that the body names (HSET).
2. It deletes every record in a pushed section that the body does not name (DEL).
3. It stores the hashes in `grove:state_hash`.

The push deletes only keys under `model_group:`, `team:`, `key:` and `deploy:`. The usage, sticky, inflight and health keys belong to pathway, and a push never deletes them.

Response: if Redis returns an error, pathway answers 500 and stores nothing. Thus the hashes never claim state that did not arrive.

The `teams` and `keys` sections are split into 256 buckets. The bucket of a record is `sha256(id)[:2]` (`domain.BucketOf`), and Grove uses the same rule. Each bucket has its own hash. Thus one new key or one suspended team causes a push of one bucket, not of every record.

### `GET /grove-admin/state-hash`

Response: the map that is stored in `grove:state_hash`, and two timestamps for an operator.

| Field | Meaning |
|---|---|
| `pushed_at` | When a push last landed on this process. A push of any section through any endpoint counts. |
| `contact_at` | When Grove last called any admin endpoint with the correct token. This call counts too. |

- Each timestamp is absent until its event occurs after the process starts.
- The timestamps are in memory, not in the store. A new process knows nothing until the next projection run.
- Grove compares the stored hashes, so pathway stores nothing else with them.
- `contact_at` is the liveness signal, because a quiet fleet gets no push for hours. `/healthz` gives it as `X-Grove-Contact-Age`, in seconds.

### Push sequence

1. Every minute, Grove calls `GET /grove-admin/state-hash`.
2. Grove compares the answer with the hashes that it computed.
3. Grove pushes only the sections and buckets that differ. A box that is in sync costs one GET.
4. pathway applies the push and stores the new hashes in one transaction.

## Usage pull

A usage pull has two calls. `GET /grove-admin/usage` sets the live counters aside and returns them. `POST /grove-admin/usage/ack` confirms what Grove recorded.

### `GET /grove-admin/usage`

Request: `GET /grove-admin/usage[?keys=p1,p2]`. With `keys`, the call covers only the listed key prefixes.

Response: `{"drains": {"<drain id>": {"<prefix>": {"<YYYY-MM-DD>": hash}}}}`. If no counter is live and no counter waits, the answer is `{"drains": {}}`.

Effect: pathway sets the live counters aside under a new drain id. These are all the live counters, or only those of the listed prefixes. The call deletes nothing.

A live counter holds the usage of one key for one UTC day. The day is the day on which this box served the requests. It comes from the clock that names the `spent:<month>` field of the key. Thus the day and the month that Grove records are those of this store.

If the day is `""`, the counter has no day. Grove records such a counter on the day of the pull.

### `POST /grove-admin/usage/ack`

Request: `POST /grove-admin/usage/ack {"acks": {"<drain id>": {"<prefix>": ["<day>", ...]}}}`. The body names the counters that Grove recorded.

Response: `{"ok": true, "count": n}`.

Effect: pathway removes the named counters from `drain:unacked` and keeps them for `usage_retention` (default three days). If a named counter does not wait, the call changes nothing for it.

### Usage drain and acknowledge sequence

1. Grove calls `GET /grove-admin/usage`, with or without `keys`.
2. pathway finds the live counters with one SCAN, with `keys` or without.
3. pathway renames each live `usage:<prefix>:<day>` to `drained:<id>:<prefix>:<day>` under a new drain id, and adds it to `drain:unacked`.
4. pathway answers every pair that is still in `drain:unacked`, including the pairs of earlier usage drains. With `keys`, it answers only the listed prefixes.
5. Grove records the usage.
6. Grove calls `POST /grove-admin/usage/ack` with the counters that it recorded.
7. pathway removes those counters from `drain:unacked` and keeps them for `usage_retention`.

One Lua call does the rename and the add of step 3. Thus a request that pathway meters during the usage drain lands completely in the drained counter or completely on a new live counter.

### Counters that Grove does not acknowledge

- If Grove never acknowledges a bucket, pathway answers it again on every usage pull, under its own drain id. The other buckets are not affected.
- Thus if Grove fails to record one key, no usage is lost and no other key waits.
- If Grove recorded a bucket but the acknowledgement was lost, Grove finds the duplicate by the (drain id, prefix, day) triple.

### Dead lines of the spool

The usage pull gives Grove the dead lines of [the spool](../metering/README.md#the-spool). `GET /grove-admin/usage` also answers these fields:

| Field | Content |
|---|---|
| `"dead": [{"id", "line", "error"}]` | The dead lines. |
| `"spool": {"depth", "replayed", "dropped", "dead"}` | `depth` is the number of lines that wait now. The other fields are counts since the process started. |

Grove lands or records each dead line. Then Grove names the line in the acknowledgement, as `"dead": ["<request id>", ...]` beside `"acks"`. pathway then removes the line. `count` in the response includes these lines.

## Other endpoints

### `GET /grove-admin/in-flight`

This endpoint is read-only.

Response: `{"maintenance": bool, "in_flight": n}`. `in_flight` counts the data requests that are past the `drain` stage. A realtime session counts until it closes.

### `GET /grove-admin/spent`

Request: `GET /grove-admin/spent?ids=a,b`. Each id is the id under which Grove pushed the key.

Response: `{"<id>": nano-USD}`. The value is the spend of the key this month on this store. A key that this store does not hold is absent from the answer.

Effect: none. pathway reads the counter that the cap is gated on in one pipelined read. The counter is `spent:<YYYY-MM>` on `key:<id>`, or `spent:total` for a key whose `budget_window` is `total`. The call does not touch the usage drains. Grove makes a cap check on this figure.

### `GET /grove-admin/provider-keys`

Request: `GET /grove-admin/provider-keys?ids=a,b`.

Response: `{id: {requests, ok, rate_limited, unauthorized, unpaid, forbidden, rejected, failed, last_used, last_rate_limited}}` for each vendor credential, since the last call. An id that pathway never dialled has zeros.

Effect: pathway deletes each `pk:<key id>` in the same transaction as the read. Thus the next call starts from zero.

### `POST /grove-admin/spend-adjust`

Request: `POST /grove-admin/spend-adjust {"key", "delta", "id"}`. `key` is the record id (sha256 hex).

Effect: pathway corrects the `spent:<YYYY-MM>` of one key for the current month on this store by `delta` nano-USD. It does this once for each `id`. For a key whose `budget_window` is `total`, pathway corrects `spent:total` instead.

Response:

| Case | Answer |
|---|---|
| A retry with an `id` that is already applied | `{"spent", "applied": false}`. Nothing moves. |
| A key that this store does not hold | 404. pathway creates no record. |

## Failure behavior

| Event | Result |
|---|---|
| Redis returns an error during a state push | pathway answers 500 and stores no part of the push. See [`POST /grove-admin/state`](#post-grove-adminstate). |
| An admin body has an unknown field | pathway answers 400 and stores nothing. See [Strict decoding](#strict-decoding). |
| The store is wiped | See [A wiped store](#a-wiped-store). |
| Grove does not acknowledge a bucket | pathway answers the bucket again on every usage pull. See [Counters that Grove does not acknowledge](#counters-that-grove-does-not-acknowledge). |
| A pull of `provider-keys` does not land | The counts are lost. These are stats, not usage. |

### A wiped store

A wiped store has no hashes. Grove reads this as a difference in every section. The next projection run builds the full state again. This is the only repair procedure, and no other is necessary.

## Constraints

- The request and response shapes in this file are the interface. If you change one, also change the Grove files `grove/pathway/snapshot.py`, `projection.py` and `usage.py`.
- Put a new route field in the binary before Grove pushes it. An older binary refuses the whole push with 400. See [Strict decoding](#strict-decoding).
