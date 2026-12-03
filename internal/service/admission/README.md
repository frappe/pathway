# service/admission: identity, model access, credit and rate limits

## Purpose

This package identifies the caller of a request and decides if the caller can use the requested model. It checks the status of the key, the credit of the key, the model grant and the rate limits. The rules themselves are pure functions in `internal/domain` (`access.go`, `limit.go`). It does not select an upstream and it does not record usage.

Main sections:

- [Layout](#layout)
- [Records](#records)
- [Admission checks](#admission-checks)
- [Model access](#model-access)
- [Credit gates](#credit-gates)
- [Rate limiting](#rate-limiting)
- [Failure behavior](#failure-behavior)

## Layout

| File | What it owns |
|---|---|
| `admission.go` | `Identify`, `Authorize`, `Admit` and `AdmitFallback`. |
| `admission_test.go` | The tests. |

## Records

The `auth` stage gives `Identify` the `Authorization` header of the request. If that header is absent, it gives the `x-api-key` header. `Identify` accepts a token with or without the `Bearer` scheme. The id of the key record is the SHA-256 of the secret, as hex.

`Identify` resolves three records in one call to the store (`Keys.Resolve`):

1. `key:<sha256(secret)>`
2. `team:<Grove Team>`, for the team that the key names
3. `model_group:<Model Group>`, for each group that the key names

A key names one team and any number of groups. Before the checks run, pathway applies the fields of the team onto the key (`KeyRecord.Under`). It also joins the grants of the groups into one grant. Thus each check reads one record.

The key record holds the policy. The team record holds the verdict.

| Record | Holds |
|---|---|
| The key record | The status, the groups, the allow and deny lists, the geography, and the cap that the key spends against with its window. |
| `team:<Grove Team>` | `limited` (Grove suspended the team), `log_payloads`, `cap_message`, and the rate limit lists `limits` and `key_limits`. |

- A team has one team record, for any number of keys. Thus one write suspends a team.
- The cap and its counter stay on the key. The store counts the spend of the key in the key record. Thus the credit check is exact for all gateways that share the store. A gateway on a different store counts the key separately.
- Grove pushes every key record to every gateway. A key has one geography, and a gateway of a different geography refuses the key with 403.
- If the store does not hold the team record of a key, pathway reads the team fields from the key record.
- A group that the store does not hold grants nothing.

For the fields of the records, see [The records themselves](../../repository/redis/README.md#the-records-themselves).

## Admission checks

Three stages of the gateway chain run the checks, in this order. The first check that fails answers the request.

| Stage | Check | Status and message |
|---|---|---|
| `auth` | The request has a credential. | 401 `missing api key` |
| `auth` | The store holds the key record. | 401 `unknown api key` |
| `quota` | The key is not pinned to a different geography. | 403 `this key is restricted to geography <geography>` |
| `quota` | The key has credit. See [Credit gates](#credit-gates). | 402 `key credits exhausted`, or the `cap_message` |
| `modelaccess` | The key is `active`. | 401 `key revoked or inactive` |
| `modelaccess` | The key has credit. This is the same check as in `quota`. | 402 |
| `modelaccess` | `CanUse(model)` is true. See [Model access](#model-access). | 403 `access not allowed for model <model>` |
| `modelaccess` | The rate limits have room. See [Rate limiting](#rate-limiting). | 429 |

- `quota` runs before pathway reads the body. `modelaccess` runs after it, because the body names the model.
- `modelaccess` calls `Authorize`, which runs `domain.Evaluate`: the status, then the credit, then the grant.
- `quota` runs before `Evaluate`. Thus a key that is not `active` and also has no credit gets the 402 of `quota`, not the 401.
- Grove pushes only active keys. A push that does not name a key removes its record, so a revoked key gets 401 `unknown api key`.
- A gateway with no geography refuses every key that is pinned.

The error type follows the status on both surfaces: `authentication_error` for 401, `billing_error` for 402, `permission_error` for 403, `rate_limit_error` for 429 and `overloaded_error` for 503.

The model lists and `GET /v1/key/balance` call `Identify` and then do their own checks. They refuse a key that is not `active` with 401 `unknown or revoked api key`, and they apply the geography pin. They do not refuse a key that has no credit.

## Model access

`CanUse` is the full access rule. If nothing grants the model, it refuses. It applies these checks in order:

1. If the deny list of the key names the model, the answer is false. The deny list wins over every grant.
2. If a group of the key grants the model, or the allow list of the key names the model, the answer is true.
3. If nothing grants the model, the answer is false.

```
deny wins over everything          key.Deny[model]        → false
otherwise, every group's grant ∪ key's own allow           → true
nothing granted it                                        → false
```

The model lists filter with the same function (`catalog.ForIdentity`). Thus a model list cannot show a model that the grant check refuses. A model list also leaves out a model that has no priced route row for the surface.

## Credit gates

There are two credit gates (`domain.ExhaustedDenial`). The `quota` stage reads both from the key record before pathway reads the body. Each gate answers 402 `key credits exhausted`, with the error type `billing_error`.

| Gate | Condition | Source |
|---|---|---|
| Team verdict | `limited` is set | Grove's verdict on the team: the team is suspended. Grove sets `limited` on the team record. pathway reads it beside each key of the team. |
| Key cap | `spent >= budget` | The store's own counter on the key record, compared with the cap of the key. |

The key cap uses these values:

- By default, the gate compares the cap of the key (`budget`) with the counter of the current UTC month on the record (`spent:<YYYY-MM>`).
- If the `budget_window` of the key is `total`, the counter is `spent:total`, which never resets.
- An absent `budget` reads as 0. The gate then refuses the key, because `0 >= 0`.
- The counter is the value that the store held when `auth` resolved the key. Requests that are in flight at that time are not in it.

For the fields of the record, see [Budget and spend](../../repository/redis/README.md#budget-and-spend).

The two gates can differ in the text of the 402:

- If the cap is spent and Grove pushed a `cap_message` for the team, the 402 carries that message. An example is the "upgrade to go on" of a trial team.
- The team verdict keeps the default text, also when the cap is spent at the same time.
- If there is no message, a client cannot tell which gate refused the request.

## Rate limiting

A limit applies per team and model, or per key for all models together.

### Limit lists

The team record holds two lists. Each list is a comma list of `<metric>:<window>:<value>[:<model>]`. Example: `requests:1m:200,total_tokens:1h:50000,requests:1m:10:openai/gpt-6-luna`.

| List | Counted under | Content |
|---|---|---|
| `limits` | `team:<team>` | The rows of the team's tier. All keys of the team use one window per model. |
| `key_limits` | `key:<prefix>` | The per-key rows of the team. Each key of the team gets the same limit on its own counter, for all models together. |

These rules apply to the lists:

- A row in `key_limits` names no model. pathway refuses a push that carries a `key_limits` row with a model.
- Example: `requests:1m:20` in `key_limits` gives the key 20 requests each minute, for any model that it calls.
- If the key record holds `limits`, pathway uses those rows in place of the `limits` of the team. It still counts them under the team.
- If the key record holds `key_limits`, pathway uses those rows in place of the `key_limits` of the team.
- Grove sends both lists on the team record only. It fills `limits` or `key_limits`, as **Limits Count Per** of the tier says.
- Only `key_limits` rows that name no model count. pathway counts them under the key prefix.
- The lower of the two lists refuses first. pathway does not compare one list with the other.

### Rows for a model

In the `limits` list, a row that names a model applies to that model only. A row that names no model is the default for every model. `domain.LimitsFor` selects the rows for the requested model in this order:

1. The rows that name the model.
2. For each metric and window that those rows do not cover, the rows that name no model.

These rules also apply:

- A row with the value 0 is no limit. It covers its metric and window as any other row does, and it counts nothing. Thus `requests:1m:0:<model>` removes the default row for that model only.
- If no row applies to the model, that list adds no check.
- If the list has no entry, there is no cap.

### Position of the check

`modelaccess` runs the rate limit check after the credit gates and the grant check. Thus a key with no balance or no grant does not use a slot. The limits are per model, so the check cannot run before the body names a model.

### Limits and fallback models

pathway admits a fallback on the limits of the team for the fallback's own model (`nextFallback`, `AdmitFallback`). It first runs the checks of `Authorize` for the fallback model.

- If a fallback is at its ceiling, pathway skips it, as it skips a fallback that is not granted.
- pathway counts the request on the team rows of a fallback model before it picks an upstream for that model. If the pick then fails, the count stays.
- pathway debits the tokens of the answer from the team rows of the model that gave the answer, and from the rows of the key.
- pathway counts the limits of the key one time, when it admits the request. It does not count them again for each fallback.

If the requested model is over its limit and the body names fallbacks, pathway does not refuse the request immediately:

1. `modelaccess` holds the 429.
2. `route` asks each fallback in turn, as it does for a model that has no upstream available.
3. The refusal counted nothing. Thus pathway admits the first fallback that has room on the rows of its team and on the key's own rows (`Admit`). The request counts on that fallback, and not on the model that the caller asked for first.
4. If pathway can use no fallback, the client gets the 429 of the first model.

A 503 from the limit store is not held. The client gets it immediately.

The key's own limit counts all models together. Thus each fallback in turn refuses a key that is at its ceiling, and the client still gets its 429.

### Metrics

| Metric | What pathway counts |
|---|---|
| `requests` | The request, when pathway admits it. A refusal counts nothing. |
| `total_tokens` | The `total_tokens` field of the usage record: prompt plus completion, as the answer reports them. Cache reads are included. |

### Windows

The windows are `1m`, `1h`, `1d` and `1M`. A window resets on the UTC clock, not at the first request of the holder.

| Window | Resets at (UTC) |
|---|---|
| `1m` | The start of the minute |
| `1h` | The start of the hour |
| `1d` | Midnight |
| `1M` | The 1st of the month |

### Counters

| Item | Value |
|---|---|
| Key | `lim:team:<team>:<model>:<metric>:<window>:<bucket>` for a team row. `lim:key:<key prefix>:<metric>:<window>:<bucket>` for a key row, which names no model. |
| Retention | Two windows. For `1M`, 62 days. |
| Bucket | `floor(unix / seconds)`, or the UTC month for `1M`, for example `2026-10` |

### Refusal

A request over a limit gets 429 with the error type `rate_limit_error`. The message is `rate limit exceeded: <value> <requests or tokens> per <window>[ on <model>] (<team or key>)`. Example: `rate limit exceeded: 200 requests per 1m on openai/gpt-6-luna (team)`.

- `Retry-After` is the number of seconds to the end of the window.
- If the counter of the next window is also at its ceiling, `Retry-After` is the number of seconds to the end of the next window. See [Overshoot of a token limit](#overshoot-of-a-token-limit).
- If `Retry-After` is more than 60 seconds, pathway also sends `X-Should-Retry: false`.
- If the request is over more than one limit, the message names the limit that resets last. It also names the holder of that limit.

### Request count and token debit

The request count is exact. The token count is checked first and debited later.

- One Lua script (`admitScript`) reads every counter of the two holders, the token counters included. A counter has room while it is below its ceiling. Only if all counters have room does the script add 1 to each `requests` counter. Thus a refusal counts nothing on either holder, and two requests cannot both get the last slot.
- pathway does not know the tokens until the answer arrives. `meter` adds them to the window in which the answer ended (`debitScript`).
- A request that crosses a token limit completes. The overshoot is the number of requests in flight multiplied by their size.
- A request with no token usage, such as audio seconds, changes only the request limits.

### Overshoot of a token limit

A counter that reaches twice its ceiling also spends the next window.

- If the counter stays below twice the ceiling, pathway carries nothing over. The next window starts whole.
- A debit can bring a token counter to twice its ceiling or more. Then the same script sets the counter of the next window to the ceiling, unless that counter is already there. Thus pathway refuses requests for that full window.
- Example with a ceiling of 100: a use of 150 owes nothing, and a use of 230 costs the next window.
- The ceiling is the one that the request was admitted under. Thus if the limit is lowered later, the usage under the old limit owes nothing.
- The window that pathway refuses in this way starts at its ceiling. Tokens that still land in it count on top of the ceiling. Such tokens come from requests that pathway admitted before and that answer late. If the counter reaches twice the ceiling again, the window after it is also spent.
- If the counter does not reach twice the ceiling again, the refused window debits nothing and the window after it starts clean.

### Requests that count

pathway counts every request that `modelaccess` admits, whatever happens after it in the chain. An example is a full engine. A 403 on the model is not counted, because `modelaccess` checks the grant before it counts.

- `retry` is after it in the chain. Thus a vendor key rotation is still one request.
- `fallback` is also after it. A fallback counts one more request on the team rows of the fallback model. The rows of the key count the request one time.
- If a response is cut short, pathway debits the usage that the response reported.
- If the store refuses a debit, pathway logs the debit and drops it. pathway never puts it in the spool, because a later replay would land in a window in which the tokens were not used.

### Scope

The counters are in the store of this gateway. Thus a limit is exact across all gateways that share the store. A gateway with its own store has separate counters.

## Failure behavior

| Failure | Result |
|---|---|
| The store fails when pathway resolves the key | 503 `key store error` |
| The store fails when pathway reads a group | 503 `group store error` |
| The store fails at the rate limit check | 503 `limit store error`. A key with no limit rows never reads the limit store. |
| The client left while the store call ran | 499 with no body |
| A push carries a limit that this binary cannot read | pathway refuses the push with 400. The message names the key or the team. |
| A push carries a `budget_window` that is not `month`, `total` or blank | pathway refuses the push with 400. The message names the key. |

pathway cannot read a limit in these cases:

- The metric is not `requests` or `total_tokens`.
- The window is not `1m`, `1h`, `1d` or `1M`.
- The value is not a whole number, or it is below 0.
- A `key_limits` row names a model.
