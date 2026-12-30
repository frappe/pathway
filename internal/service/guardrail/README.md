# Guardrails

A guardrail checks a prompt against what the caller's team asked for, before the request is
routed. The `guardrail` stage ([middleware](../../transport/http/middleware/README.md)) calls
`Apply` once per request, below `payloadlog` and above `route`. The stage owns the HTTP part: the
refusal, the re-encode, `State.Forward`, `X-Grove-Redacted`. This package owns the checks.

| guardrail | on when | what it does |
|---|---|---|
| secrets (`secrets.go`) | the team's `secrets` is `redact` | every API key, token and private key in the prompt becomes `[SECRET:<format>]`. See [Secrets in a prompt](#secrets-in-a-prompt) |

## Add a guardrail

One file here and one call in `Apply` (`guardrail.go`). There is no registry and no list in
`config.json`: which guardrails run is the team's policy, read off the key record, not a setting
of the box.

- Its policy is a field on `domain.TeamRecord` that `Under` copies onto the key. A pushed field
  ships in this binary before Grove writes it.
- It changes `transform.Body` in place and names what it replaced. `Apply` hands the names to the
  stage, which re-encodes once however many guardrails changed the body.
- A refusal is a `domain.Denial`, returned as the error. A body that cannot be checked is refused,
  never forwarded unchecked.
- Rewrite only the string that needs it, as `prompttext.go` does: a body decoded and encoded again
  reorders a tool call's arguments, and a thinking block that changed is refused upstream.
- It runs once. Every retry and fallback is sent what it left.

## Secrets in a prompt

The [payload log](../../transport/http/middleware/README.md#the-payload-log) keeps secrets out of
what we store. This guardrail keeps them out of what we send: for a team whose `secrets` is
`redact` (pushed on `team:<Grove Team>`, off by default), a key in the prompt is replaced with
`[SECRET:<format>]` before the request is routed, so no upstream, ours or a vendor's, receives
it. Same formats and placeholder as the log (`secretFormats` in `secrets.go`, which the log reads
through `RedactSecrets`), less one: `0x` and 64 hex is an Ethereum key and every transaction
hash, and a prompt about a transaction must arrive whole.

A wrong match in a log line harms nothing; in a request it breaks it. Anthropic refuses a
conversation whose thinking block was edited, an encrypted reasoning blob can hold a run shaped
like a key by chance, and a presigned image URL carries the access key id the vendor fetches it
with. So it opens only what the model reads as text (`prompttext.go`):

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

