# Admission

Three records, resolved in one call — `key:` → `team:` → `model_group:`. A key names one team and
any number of groups; the team's verdicts are applied onto the key (`KeyRecord.Under`) and the
groups' grants are unioned into one before the gates run, so every gate reads one record.

**The key is the policy; the team is the verdict.** Everything that is the key's — models,
geography, its own rate limits, and the cap it spends against — sits on the key. What is the
team's — `limited` (its balance is spent), `log_payloads`, `secrets` (what is done with a secret in a prompt), and the rate limits a key with none of its own runs under — sits on `team:<Central
Team>`, one record however many keys the team holds, so suspending a team is one write. The cap and
its counter stay on the key: a key lives on one geography's store, that store holds the key's whole
cap and counts all its spend, so the gate is exact however many other keys the team holds
elsewhere. A key whose team record the store does not hold is read as pushed — the fields a control
plane from before teams wrote onto it — until the cleanup release, when it is a 503.

`Evaluate` then runs three gates, in this order:

| Gate | Status | Why in this position |
|---|---|---|
| key is `active` | 401 | Checked first: a revoked key is 401 even when it is also over quota, because the key is the thing that is wrong |
| key has credit | 402 | `limited` is a pushed flag (the control plane's verdict on the team); `spent >= budget` is this Redis's own counter against the key's cap — this UTC month's, or everything since the push when the key's `budget_window` is `total` — 0 until the control plane sets one. Either → 402 |
| `CanUse(model)` | 403 | |

`CanUse` is the whole access rule and fails closed:

```
deny wins over everything          key.Deny[model]        → false
otherwise, every group's grant ∪ key's own allow           → true
nothing granted it                                        → false
```

`/v1/models` filters its list with the *same function*, so the catalogue can never advertise
something the inference path would refuse.

## Credit gates

Two, both read off the key record before the body is, both answering 402
`key credits exhausted`. The control plane's: its verdict on the team, flipped as `limited` and
pushed onto every key of the team. This box's own: `spent >= budget`, the key's monthly
cap against this month's counter on the record (see [The records themselves](../../repository/redis/README.md#the-records-themselves)). The cap's 402
says its team's `cap_message` when the control plane pushed one (a trial team's "upgrade to go on");
the team's verdict keeps the default text. Without a message a client cannot tell which one
refused it.

## Rate limiting

Per team and model, or per key with every model together. Two lists, each a comma list
of `<metric>:<window>:<value>[:<model>]`, e.g.
`requests:1m:200,total_tokens:1h:50000,requests:1m:10:openai/gpt-6-luna`:

- `limits` on the team's record — its tier's rows, counted under `team:<team>`, so however many
  keys the team holds they draw on one window per model. A key record still carrying `limits`, as
  a control plane from before team records pushed them, runs under those instead.
- `key_limits` on the team's record — its per-key rows, counted under `key:<prefix>`: the same
  limit for every key of the team, each on its own counter, **every model together**. They name
  no model (a push carrying one that does is refused), so `requests:1m:20` is 20 a minute for the
  key whatever it calls. A key record still carrying `key_limits`, as a control plane that kept
  rows on the key pushed them, runs under those instead. Whichever of the two lists is lower
  refuses first; nothing checks one against the other.

In the team's list, a row naming a model holds on that model alone; a row naming none is the
default on every model. For the model asked for, the list resolves (`domain.LimitsFor`): the rows naming it,
and on every metric and window none of those covers, the blank rows. A row at 0 is no limit: it
covers its metric and window like any other and counts nothing, so `requests:1m:0:<model>` lifts
the blank row on that model alone. No row reaching the model = no gate from that list. No entry at all = uncapped. Checked in `modelaccess`, after the credit
gates and the grant: a key with no balance or no grant does not use up a slot, and the limits
are per model, so they cannot run before the body names one. A fallback picked below is admitted
on the team's limits for its own model (`nextFallback`, `AdmitFallback`): one at its ceiling is
passed over like one not granted, and the answer's tokens are debited from the model that gave
it. The key's limits are counted once, when the request is admitted, not again per fallback.

A model over its limit is not refused while the body names fallbacks: `modelaccess` holds the 429
and `route` asks each fallback in turn, as it does for a model with nowhere to go. The refusal
counted nothing, so the first fallback with room is admitted on its team's rows and the key's own;
the request counts there, and not on the model first asked for. With every fallback over a limit
too, the client gets the first model's 429. A key's own limit counts every model together, so a
key at its ceiling is refused by each fallback in turn and gets its 429 all the same.

| | |
|---|---|
| Metrics | `requests` — counted as the request is admitted. `total_tokens` — prompt + completion as the answer reports them, cache reads included. `concurrent_sessions` — no window, see [Sessions open at once](#sessions-open-at-once) |
| Windows | `1m` `1h` `1d` `1M`. They reset on the UTC clock (top of the minute, the hour, midnight, the 1st), not from the holder's first request |
| Counter | `lim:<team\|key>:<id>:<model>:<metric>:<window>:<bucket>`, kept two windows. Bucket = `floor(unix / seconds)`, or `2026-10` for the month |
| Refusal | 429 `rate limit exceeded: 200 requests per 1m on openai/gpt-6-luna` (`rate_limit_error`; no `on …` for a key's own limit, which counts every model together), `Retry-After` = seconds to the window's end — the next window's, when this one reached twice its ceiling and so spent that too — and `X-Should-Retry: false` beside it when that is over a minute away. Over several limits at once, the one that resets last is named. The access line's `reason` (and an attempt line's) is the same text |

**Requests are exact, tokens are check-then-debit.** One Lua script reads every counter of both
holders and, only when all have room, counts the request — so a refusal counts nothing, on either,
and two requests cannot both take the last slot. Tokens are unknown until the answer: `meter` adds them to the window the answer
ended in. The request that crosses a token limit completes; the overshoot is the requests in flight
times their size. A request with no token usage (audio seconds) moves only the request limits.

**Twice the ceiling spends the next window too.** An overshoot short of twice the ceiling is let
go: the next window is whole. A debit that takes a token counter to twice its ceiling or past it
starts the next window's counter at the ceiling, in the same script, so that whole window is
refused: 150 used on a ceiling of 100 owes nothing, 230 costs the next window. The ceiling is the
one in force at the debit, so a limit lowered later owes nothing for what was used under the old
one. The window refused this way starts at its ceiling, so tokens that still land in it (requests
admitted before, answering late) count on top, and reaching twice the ceiling again spends the one
after. Otherwise it debits nothing, and the window after it starts clean.

What counts: every request `quota` admits, whatever happens below it (a 403 on the model, a full
engine). `fallback` and `retry` sit below, so a fallback model or a vendor key rotation is still
one request. A response cut short
is debited what usage it reported. A debit the store refuses is logged and dropped, never spooled:
replayed later, it would land in a window the tokens were not used in.

Scope: the counters live in this gateway's store, so a limit is exact across every gateway sharing
it and separate on a gateway with its own Redis. The limit store failing is a 503 for a key with
limits; one without never reads it. A push carrying a limit this binary cannot read is refused 400,
naming the key.

## Sessions open at once

`concurrent_sessions` is a limit row like the others, in the same two lists, with its window left
blank since it counts none: `concurrent_sessions::5` or, for one model, `concurrent_sessions::2:morph/transcribe-live`.
It caps what a holder has open at once: every request still being answered, a stream included, and
every realtime session. It resolves as every row does: the team's counts per model, the row naming
the model standing in for the one naming none; a key's own counts every model together. A value of
0 is no cap.

`modelaccess` checks it on every request, after the grant and before the rate limits, so one
refused here counts as no request. Past the cap the answer is 429
`concurrent session limit reached: 5 open at once on morph/transcribe-live` (no `on …` for a
key's own), with no `Retry-After`: nothing says when one will end. On a realtime connect that is
the handshake's own answer, before any upgrade. The slot is given back when the request ends,
however it ends: the answer sent, the client gone, a realtime session over or its handshake refused.

A request past the cap is refused even when it names fallbacks: the slot is the request's,
whichever model serves it, and it is counted on the model asked for.

Everything open is counted, capped or not, so a cap pushed later holds against what is already
open; it closes none of it. How fast requests arrive is the `requests` rows' business.

Scope: the count is this process's own (`Service.OpenSession`), not the store's, and the store's
limit scripts are never handed these rows. A restart drops what is open and its counts together,
so nothing leaks; a geography running two gateways allows the cap on each. An idle realtime
session holds its slot until it closes or reaches `realtime_max_duration`.
