# service/routing: route selection, capacity, session affinity, ejection and fallback

## Purpose

This package selects the upstream for a request: an engine, an ingress or a vendor. It removes the rows that cannot serve the request, then picks one row by health, region, capacity, session and load. This README also describes passive ejection and fallback models. The package does not decide if the caller can use the model.

Main sections:

- [Layout](#layout)
- [Route kinds](#route-kinds)
- [Route selection](#route-selection)
- [Session affinity](#session-affinity)
- [Passive ejection](#passive-ejection)
- [Vendor key ring](#vendor-key-ring)
- [Fallback models](#fallback-models)
- [Ingress tier](#ingress-tier)
- [Failure behavior](#failure-behavior)
- [Constraints](#constraints)

## Layout

| File | What it owns |
|---|---|
| `routing.go` | `Pick`, the filters that the two routers share, and `CanServe`. |
| `engine.go` | The engine router (`pickEngine`), the wait for capacity, the ingress tier (`PickReplica`) and `Release`. |
| `vendor.go` | The vendor router (`pickVendor`) and the key ring (`PickKey`, `KeyRing`). |
| `routing_test.go` | The tests. |

The rule of the pick itself is `domain.PickRoute` in `internal/domain/route.go`.

## Route kinds

A model has rows of one kind only. Either every row is an engine row or an ingress row (`direct`/`ingress`), or every row is a vendor row (`provider`). pathway refuses a push that mixes the kinds with 400.

If the store still holds a mixed table, `Pick` ignores its vendor rows and logs a warning one time for each model.

## Route selection

`routing.Pick` does these steps in order. Each filter drops rows. If a filter leaves no row, `Pick` refuses the request and dials nothing.

| Step | What `Pick` does | Refusal when no row is left |
|---|---|---|
| 1 | It reads the route table of the model (`deploy:<model>`). | 503 `model unavailable` |
| 2 | It drops every row on which a request cannot be charged (`domain.Route.IsPriced`). See [Unpriced rows](#unpriced-rows). | 503 `model unavailable` |
| 3 | It drops every row that does not serve the surface and the path. See [Surface and path](#surface-and-path). | 404 `<model> does not serve <path>` |
| 4 | For a fallback model only, it drops every row that does not take the inputs of the request. See [Inputs](#inputs). | 404 `<model> does not take <inputs> input` |
| 5 | It drops every row that denies a tool that the request names. See [Denied tools](#denied-tools). | 400 `<model> does not run <name>` |
| 6 | It gives the table to one of the two routers. See [Routers](#routers). | See [Pick order](#pick-order). |

### Unpriced rows

If the pricing from Grove has not reached a model, pathway handles the model as follows:

- A request for the model gets 503 `model unavailable`.
- The model is not in the model lists.
- pathway logs the model one time in the life of the process, as an error.

Such a row has no pricing, or a pricing with no id or no counter table.

A pricing whose rates are all 0 is a pricing. That model is free on purpose.

An ingress (`PickReplica`) gets no pricing in the push and asks for none.

### Routers

Both routers use the rule of `domain.PickRoute`. See [Pick order](#pick-order).

| Router | File | Steps of the pick order | After the pick |
|---|---|---|---|
| Engine router | `engine.go` | All five steps. Before them, it marks each ejected row as not healthy. | It pins the session and claims an in-flight slot. |
| Vendor router | `vendor.go` | Only steps 1 and 2 can change the result. | It takes the next credential in the key ring of the row. See [Vendor key ring](#vendor-key-ring). |

pathway never counts, ejects or pins a vendor row. Thus the capacity, stickiness and in-flight steps have no effect on a vendor row.

### Pick order

`domain.PickRoute` decides in this order. Each step makes the set of rows smaller for the next step.

1. Healthy and routable. A row must be `healthy` and have a non-empty `engine_url`. Grove pushes `healthy`, and [passive ejection](#passive-ejection) can then change it to not healthy. If no row is left, the result is 503 `no healthy server for model`.
2. Region tier. If the gateway has a region and a row shares it, pathway drops all other rows. See [Region tier](#region-tier).
3. Capacity. pathway drops a row if its in-flight count is at its `capacity` or above. If no row is left, pathway waits for a slot, then the result is 429 `every replica of <model> is at capacity`. See [Capacity](#capacity).
4. Stickiness. If the session of the caller is pinned to a row that is still in the set, that row is the result. Capacity comes before stickiness by design. A warm prefix cache is not worth a wait behind a full engine when a different replica is idle.
5. Least in flight. If no row is pinned, the result is the row with the fewest live requests. If two rows are equal, the first one is the result.

### Region tier

There are two tiers only, and no rank inside a tier. A cross-region hop costs much more than the difference between two remote regions. Thus an order for the remote regions gives a precision that no caller can notice. A row with no region counts as remote. This is the safe reading of an unknown region.

### Capacity

- The capacity of an engine row is the `max_num_seqs` of the replica. If that field is blank, Grove sends the default concurrency of the engine class. An ingress row carries the sum of the replicas behind it.
- A capacity of 0 means that the row has no cap.
- If no row has room, pathway waits up to `capacity_wait` (default `0s`) for a slot. It reads the counts again every 50ms. It claims nothing while it waits.
- After the wait, the result is 429. The status is 429 and not 503 by design: the model is up, and the caller can come back shortly. If the client leaves during the wait, the wait ends with the same 429.
- The counts are per `engine_url` in the store (`inflight:<engine URL>`). All gateways on the store share them.
- The slot belongs to the request until the `meter` stage calls `Release`.

## Session affinity

A caller names its session with the `X-Grove-Session` header or the `user` field of the body. If both are present, the header wins. An upgrade request has no body, so pathway reads `user` from the query string. pathway keeps the pin at `sticky:<session>` for 30 minutes. The pin holds a caller to one engine, so the prefix cache of the caller stays warm.

Each pick with a session writes the pin again, for the row that it picked. Thus the 30 minutes start again at each request. If the pinned row is full or not healthy, the pin moves to the row that pathway picked in its place.

By default, pathway balances a caller that names no session. If `synthetic_session_ttl` is more than 0, pathway makes a session from the first 24 hex characters of `sha256(meter_id|model)`. The pin then lasts for `synthetic_session_ttl`. This pins an API key to one engine for each model, which is the behavior of a fleet with a single placement. Use this setting if balancing causes a problem.

Behind an ingress, the same rule runs one tier lower, with `sha256(session)` as the key. The gateway sends the key in `X-Grove-Session-Key`, and the ingress keeps its pin for 30 minutes.

- The pin of the gateway selects a network.
- The pin of the ingress selects a box. The box is the place where a cache stays warm.
- The hash is the boundary. The gateway never learns which box serves the request. The ingress never learns which tenant sent it.

pathway never pins a vendor row, and it picks a fallback model with no session.

## Passive ejection

pathway has no prober. Each request reports how its hop went. Three consecutive failures take a target out of rotation for 60 seconds. A success clears the count fully. Thus the three failures must be in a row, not three in total.

- The target is the `engine_url` of an engine row or an ingress row. The count is in `health:<engine URL>`.
- Each failure adds 1 and sets the TTL of the count to 60 seconds. Thus a count that gets no failure for 60 seconds is gone.
- The engine router of a gateway reads the counts at each pick. A row with a count of 3 or more (`domain.EjectAfter`) is not healthy for that pick.
- All gateways on the store share the counts.
- The ingress tier ejects nothing.

pathway decides if a hop is a failure with these checks, in order (`domain.IsHopFailure`):

1. A 503 that carries `X-Grove-Reason: no-replica` is not a failure. See [No-replica answers](#no-replica-answers).
2. An upstream that answered and then did not finish is a failure, for any status that it sent. Either its body broke off (`cut=upstream`), or it sent nothing for the read timeout (`cut=upstream_idle`).
3. A client that left before the upstream answered is not a failure. The count does not change in either direction. See [Clients that leave](#clients-that-leave).
4. A connection error, a 502, a 503 or a 504 is a failure. These mean that the hop is broken.
5. Any other status below 500 is a success, and it clears the count.
6. Any other 5xx changes nothing.

Passive ejection costs less than active probes and has better information. A probe tests a path that no customer is on.

### No-replica answers

A 503 with `X-Grove-Reason: no-replica` means that an ingress answered correctly, and one model has no replica behind it. If pathway counted this answer, one model without a placement could take an ingress out of rotation for every other model on it.

### Clients that leave

- A client that left before the upstream answered: the hop has no status. Without this rule, pathway would read it as a dead connection. Three impatient clients in a row would then take a healthy model away from all callers for one minute.
- A client that leaves in the middle of a good answer is not a failure. It clears the count as any served request does.
- A client that stops reading a good answer for the read timeout is not a failure. It also clears the count.
- If an upstream ends a stream early but cleanly, pathway cannot tell it from a stream that finished. It counts as served.

### Vendor rows

Passive ejection applies to engine rows and ingress rows only. pathway never counts or ejects a vendor row, for two reasons:

- A vendor row has no sibling row to move traffic to.
- Its counter would be its base URL, which every model on that vendor front shares.

A 5xx from a vendor goes to the caller. If the caller named fallbacks, it moves the request to the next fallback model.

## Vendor key ring

A vendor row carries a ring of credentials. An engine row or an ingress row has one credential, its `internal_key`.

- `PickKey` takes the keys of a ring in turn (round robin). The cursor is per ring and per process. A ring is named by its key ids in order.
- After a key fails, the `retry` stage asks `KeyRing.Next` for the next key. It moves only for a failure of the key itself (`domain.Rotates`).
- `Next` gives the first key after the failed one that is not spent in this request.
- A rate-limited key is spent until every other key is spent too. Then `Next` opens the rate-limited keys one more time.
- A key that the vendor refused for its credential, its account, the model or the region is dead for the rest of the request (`domain.Retires`).
- When no key is left, the client gets the answer of the last attempt. For a refusal of the credential or the account, the client gets the gateway's 502 `upstream unavailable`.

For the full rules and the answers to the client, see [Retry after a key failure](../../repository/redis/README.md#retry-after-a-key-failure).

## Fallback models

A caller can name other models that take the request when the requested model cannot. The caller names them in a JSON body:

```json
{"model": "qwen/qwen3-4b", "messages": [], "fallbacks": ["anthropic/claude-sonnet-5-5"]}
```

- `fallbacks` holds at most 3 names (`domain.MaxFallbacks`). Any other content in `fallbacks`, or a blank name, gets 400 `fallbacks must be a list of at most 3 model names`.
- Only a JSON body can name fallbacks. An upgrade request and a multipart body cannot.
- The field never reaches an upstream.
- The gateway never selects a fallback by itself. The caller named the model and pays its price.

### When pathway tries a fallback

pathway tries the fallbacks in list order. It moves to the next fallback in these cases, in the order that the code checks them:

1. The model is over one of the rate limits of the caller. pathway dials nothing before this check. See [Rate limiting](../admission/README.md#rate-limiting).
2. `route` finds no upstream for the model: the model has no priced row (503), no server is healthy (503), or every server is full (429). pathway dials nothing before this check.
3. The answer of the upstream says that the model cannot serve here (`domain.MovesModel`). See [Answers that move a request](#answers-that-move-a-request).
4. The model that serves is itself a fallback, and it refuses the request with any status from 400 up. See [Fallbacks that refuse a request](#fallbacks-that-refuse-a-request).

pathway does not try a fallback in these cases:

- The model that the client asked for refuses the request itself, for example with a 400 for a field that it does not accept (`caller_fault`). pathway relays the answer immediately.
- `route` refuses the model that the client asked for with 404 or 400: the surface, the path or a denied tool.
- The client left.

### Answers that move a request

`domain.MovesModel` is true for these failure classes:

| Class | Meaning |
|---|---|
| `transient` | A 5xx of the upstream, or a connection that failed. For the second case, pathway answers its own 502 `upstream unavailable`. |
| `timeout` | The dial or the wait for the headers of the upstream ran out. pathway answers its own 504 `upstream timed out`. |
| `model_gone` | The vendor retired the model. |
| `rate_limit`, `credential`, `quota`, `model_access`, `region_blocked` | A key failure that `retry` could not rotate away, after it tried every key of the model. |

The classes `caller_fault`, `unknown` and `cancelled` do not move a request off the model that the client asked for.

### Fallbacks that refuse a request

A fallback that does not accept the request as written costs one dial, not the request. The reason is that models on one shape still differ in what they accept.

### Checks on each fallback

pathway does not check the list when the request arrives. It checks each fallback at its turn, and skips a fallback that cannot serve. The checks are in this order:

1. The key must pass the checks of `Authorize` for the fallback, as for any model: an active key, credit and the grant. If not, pathway skips it.
2. The fallback must have room on the rate limits of the team for its own model. If not, pathway skips it. See [Rate limiting](../admission/README.md#rate-limiting).
3. The fallback must have priced routes at this time. If not, pathway skips it.
4. The fallback must have a route on this surface and path. If not, pathway skips it without a dial. See [Surface and path](#surface-and-path).
5. A fallback that declares its inputs must accept what the request carries. If not, pathway skips it. See [Inputs](#inputs).
6. The vendor row of the fallback must not deny a tool that the request names. If it does, pathway skips it. See [Denied tools](#denied-tools).
7. pathway picks a route for the fallback with no session. Thus the pin of the caller stays on the model that the caller asked for. If no row is healthy or has room, pathway skips the fallback.

pathway logs each skip as `fallback skipped`, with the model and the reason.

A fallback that pathway dials can still refuse the request. Examples are a model that declares no inputs and gets an image, and any model that gets a field it does not accept. That fallback costs one dial, and pathway tries the next one.

### Surface and path

Nothing translates between the OpenAI shape and the Anthropic shape. A model answers only on the paths that its outputs allow.

### Inputs

A model that takes `["text"]` does not get a request that contains an image. pathway looks for the image parts and the file parts of `messages`, on both shapes. This check applies to fallbacks only. pathway never applies it to the model that the caller asked for.

### Denied tools

The check uses `denied_tools` of the vendor row. See [`denied_tools`](../../repository/redis/README.md#denied_tools). This check also applies to the model that the caller asked for, which gets 400. The reason is that a tool that the vendor runs is a bill, not only a round trip.

### Body of each attempt

Each attempt starts from the body that the client sent. pathway rewrites the body for the vendor of that attempt (see [The client interface](../vendor/README.md#the-client-interface)). Example: a request with `max_tokens` reaches DeepSeek under that name, and reaches OpenAI as `max_completion_tokens`.

### Responses that have started

pathway never moves a response that has started. It makes the decision on the status line. After a 200 goes out, the client holds a part of the answer of one model.

- If a stream breaks after that, it ends in the error event of [Streaming](../../transport/http/proxy/README.md#streaming). The stream stays on the model that started it. pathway bills the usage that the model reported.
- The same applies to a vendor that answers 200 and puts its error in the first event of the stream. The gateway does not read ahead, so it relays that answer too.

### No model left

If no model is left, the client gets the answer of the last model that pathway dialed: its status and its body. The exception is a refusal of the gateway's own credential, for which the client gets the gateway's 502 `upstream unavailable`. If pathway dialed no model, the client gets the refusal of the model that it asked for.

### Billing and reporting

- pathway bills the request one time, on the model that served it. The usage is recorded under that model and its pricing.
- The access line and the payload line carry the model as `fallback`, or `-` when the first model served.
- The client reads the model from the response. pathway sets `X-Grove-Fallback: <model>` on every answer that is not from the first model. An audio body has no other place for this information. The `model` field of the body also names the model.
- The model that failed gives its slot back, and its hop counts for [passive ejection](#passive-ejection). It leaves an `attempt` line on the access log (see [Correlation](../../transport/http/middleware/README.md#correlation)).

## Ingress tier

On an ingress, the `pick` stage calls `PickReplica`. It runs [Pick order](#pick-order) on the replica table of the ingress, with these differences:

- The model comes from the `X-Grove-Model` header and the session key from `X-Grove-Session-Key`. The ingress reads no body.
- There is no region tier, no ejection, no wait for capacity and no pricing check.
- The ingress pins the session key for 30 minutes and claims an in-flight slot. The `pick` stage releases the slot.

The ingress answers a refusal with the reason in the `X-Grove-Reason` header and in the body, as `{"error": {"message": "<reason>", "type": "grove_ingress"}}`.

| Case | Status | Reason |
|---|---|---|
| The ingress has no route table for the model, or no healthy replica | 503 | `no-replica` |
| Every replica is full | 429 | `at-capacity` |

The gateway reads the reason. A `no-replica` answer does not count against the ingress. See [No-replica answers](#no-replica-answers).

## Failure behavior

| Failure | Result |
|---|---|
| The store fails when `Pick` reads the route table | 503 `model unavailable`, and an error line `route store unreadable`. |
| The store fails when the engine router reads the counts, the pin and the failure counts | A warning. pathway picks the first healthy row, with no pin and no ejection. |
| The store fails at the pin, the claim or the release | A warning. The request goes on. |
| The store does not answer the `PING` of `CanServe` | `/healthz` answers 503 `store unreachable`. |

## Constraints

Least in flight balances concurrent traffic. It does not balance sequential traffic.

- A sequential caller releases its slot before the next pick. Then both replicas read zero, and the tie selects the first replica.
- This is acceptable for one client that sends many requests, because it keeps a prefix cache warm.
- A fleet of many sequential clients pins all of them to one engine.
