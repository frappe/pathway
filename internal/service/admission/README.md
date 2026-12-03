# service/admission: identity, model access, credit and rate limits

## Purpose

This package identifies the caller of a request and decides if the caller can use the requested model. It checks the status of the key, the credit of the key, the model grant and the rate limits. It does not select an upstream and it does not record usage.

Main sections:

- [Records](#records)
- [Admission checks](#admission-checks)
- [Model access](#model-access)
- [Credit gates](#credit-gates)
- [Rate limiting](#rate-limiting)
- [Failure behavior](#failure-behavior)

## Records

pathway resolves three records in one call, in this order:

1. `key:`
2. `team:`
3. `model_group:`

A key names one team and any number of groups. Before the checks run, pathway applies the verdicts of the team onto the key (`KeyRecord.Under`). It also joins the grants of the groups into one grant. Thus each check reads one record.

The key record holds the policy. The team record holds the verdict.

| Record | Holds |
|---|---|
| The key record | The models, the geography, the key's own rate limits, and the cap that the key spends against. |
| `team:<Central Team>` | `limited` (the balance of the team is spent), `log_payloads`, and the rate limits for a key that has none of its own. |

- A team has one team record, for any number of keys. Thus one write suspends a team.
- The cap and its counter stay on the key. A key is on the store of one geography. That store holds the full cap of the key and counts all its spend. Thus the credit check is exact, for any number of keys that the team holds in other geographies.
- If the store does not hold the team record of a key, pathway reads the key record as Grove pushed it. The team fields are then on the key record, where a Grove version without team records writes them.

## Admission checks

`Evaluate` runs three checks in this order. The first check that fails gives the status.

1. The key is `active`. If it is not, the status is 401. This check is first because the key itself is wrong. Thus a revoked key gets 401 even when it is also over quota.
2. The key has credit. If it does not, the status is 402. See [Credit gates](#credit-gates).
3. `CanUse(model)` is true. If it is not, the status is 403. See [Model access](#model-access).

After these checks, pathway checks the rate limits. See [Rate limiting](#rate-limiting).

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

`/v1/models` filters its list with the same function. Thus the model list cannot show a model that the inference path refuses.

## Credit gates

There are two credit gates. pathway reads both from the key record before it reads the body. Each gate answers 402 `key credits exhausted`.

| Gate | Condition | Source |
|---|---|---|
| Team verdict | `limited` is set | Grove's verdict on the team. Grove sets `limited` on the team record. pathway reads it beside each key of the team. |
| Key cap | `spent >= budget` | The store's own counter on the key record, compared with the cap of the key. |

The key cap uses these values:

- By default, the gate compares the monthly cap of the key with the counter of the current UTC month on the record.
- If the `budget_window` of the key is `total`, the counter is for everything since the push.
- The cap is 0 until Grove sets one.

For the fields of the record, see [The records themselves](../../repository/redis/README.md#the-records-themselves).

The two gates can differ in the text of the 402:

- If the cap is spent and Grove pushed a `cap_message` for the team, the 402 carries that message. An example is the "upgrade to go on" of a trial team.
- The team verdict keeps the default text.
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
- If a key record still carries `limits`, pathway uses those rows instead of the team's. An older Grove version, from before team records, pushes them there.
- If a key record still carries `key_limits`, pathway uses those rows instead of the team's. A Grove version that keeps rows on the key pushes them there.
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

pathway admits a fallback on the limits of the team for the fallback's own model (`nextFallback`, `AdmitFallback`).

- If a fallback is at its ceiling, pathway skips it, as it skips a fallback that is not granted.
- pathway debits the tokens of the answer from the model that gave the answer.
- pathway counts the limits of the key one time, when it admits the request. It does not count them again for each fallback.

If the requested model is over its limit and the body names fallbacks, pathway does not refuse the request immediately:

1. `modelaccess` holds the 429.
2. `route` asks each fallback in turn, as it does for a model that has no upstream available.
3. The refusal counted nothing. Thus pathway admits the first fallback that has room on the rows of its team and on the key's own rows. The request counts on that fallback, and not on the model that the caller asked for first.
4. If every fallback is also over a limit, the client gets the 429 of the first model.

The key's own limit counts all models together. Thus each fallback in turn refuses a key that is at its ceiling, and the client still gets its 429.

### Metrics

| Metric | What pathway counts |
|---|---|
| `requests` | The request, when pathway admits it. |
| `total_tokens` | Prompt plus completion, as the answer reports them. Cache reads are included. |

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
| Key | `lim:team:<id>:<model>:<metric>:<window>:<bucket>` for a team row. `lim:key:<id>:<metric>:<window>:<bucket>` for a key row, which names no model. |
| Retention | Two windows |
| Bucket | `floor(unix / seconds)`, or the month for `1M`, for example `2026-10` |

### Refusal

A request over a limit gets 429 with the error type `rate_limit_error`. Example message: `rate limit exceeded: 200 requests per 1m on openai/gpt-6-luna (team)`.

- `Retry-After` is the number of seconds to the end of the window.
- If the window reached twice its ceiling, it also spent the next window. Then `Retry-After` is the number of seconds to the end of the next window.
- If `Retry-After` is more than one minute, pathway also sends `X-Should-Retry: false`.
- If the request is over more than one limit, the message names the limit that resets last. It also names the holder of that limit.

### Request count and token debit

The request count is exact. The token count is checked first and debited later.

- One Lua script reads every counter of the two holders. Only if all counters have room does the script count the request. Thus a refusal counts nothing on either holder, and two requests cannot both get the last slot.
- pathway does not know the tokens until the answer arrives. `meter` adds them to the window in which the answer ended.
- A request that crosses a token limit completes. The overshoot is the number of requests in flight multiplied by their size.
- A request with no token usage, such as audio seconds, changes only the request limits.

### Overshoot of a token limit

A counter that reaches twice its ceiling also spends the next window.

- If the overshoot is less than twice the ceiling, pathway carries nothing over. The next window starts whole.
- A debit can bring a token counter to twice its ceiling or more. Then the same script starts the counter of the next window at the ceiling. Thus pathway refuses requests for that full window.
- Example with a ceiling of 100: a use of 150 owes nothing, and a use of 230 costs the next window.
- The ceiling is the one in force at the debit. Thus if the limit is lowered later, the usage under the old limit owes nothing.
- The window that pathway refuses in this way starts at its ceiling. Tokens that still land in it count on top of the ceiling. Such tokens come from requests that pathway admitted before and that answer late. If the counter reaches twice the ceiling again, the window after it is also spent.
- If the counter does not reach twice the ceiling again, the refused window debits nothing and the window after it starts clean.

### Requests that count

pathway counts every request that `modelaccess` admits, whatever happens after it in the chain. An example is a full engine. A 403 on the model is not counted, because `modelaccess` checks the grant before it counts.

- `fallback` and `retry` are after it in the chain. Thus a fallback model or a vendor key rotation is still one request.
- If a response is cut short, pathway debits the usage that the response reported.
- If the store refuses a debit, pathway logs the debit and drops it. pathway never puts it in the spool, because a later replay would land in a window in which the tokens were not used.

### Scope

The counters are in the store of this gateway. Thus a limit is exact across all gateways that share the store. A gateway with its own store has separate counters.

## Failure behavior

- If the limit store fails, a key with limits gets 503. A key without limits never reads the limit store.
- If a push carries a limit that this binary cannot read, pathway refuses the push with 400 and names the key.
