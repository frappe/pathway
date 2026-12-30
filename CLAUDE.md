## Main Rules

- Read the root `README.md` first, then the README of the package you are changing: each holds that package's rules and how-tos.
- One concern per file, named for it (`vendor/openai.go`, `transform/cachekey.go`). A new upstream, transform or middleware is a new file, not a branch in an existing one.
- Keep comments short. Remove comments that restate the code.
- A comment says why, in one to three lines. Longer explanation belongs in the package README or the commit message.
- Do not create or commit plan/planning markdown files (e.g. `plan_*.md`); keep them out of git.

## Design Expectations

Four rings under `internal/`, and imports only point inward:

```
transport/http   net/http, TLS, the middleware chain, the proxy
service          admission, routing, metering, catalog, transform, guardrail, vendor, provisioning
domain           the rules as pure functions: stdlib only, no I/O
repository       storage interfaces; redis/ and memory/ implement them
cmd/pathway      the only package that knows all four exist
```

`cmd/pathway/architecture_test.go` enforces the import rules. Do not weaken that test to make a change fit; move the code to the ring it belongs in.

- A decision (who may call, which engine, what it cost) is a pure function in `domain`. A service fetches, applies the rule and acts. `transport/http` holds no decisions.
- Extend through a seam, not a handler edit:
  - needs the request or response, or may refuse: a **middleware** (one file, one `Register`, a name in the chain)
  - rewrites the request body: a **transform** (one file, one `Register`, a name in the list)
  - checks a prompt for a team that asked: a **guardrail** (one file in `service/guardrail/`, one call in `Apply`)
  - changes where data lives: a **repository implementation** (one folder, one line in `main.go`)
  - changes what the store already holds: a **patch** (one file in `repository/redis/patches/`, one line in its list)
  - an upstream differs: a method on that vendor's type in `service/vendor/`
- Chain order is the semantics. `drain` stays above `auth`; `meter` stays directly below `route`. Anything that claims an in-flight slot must release it.
- A refusal is a `domain.Denial`, answered through `transport/respond`. Do not add per-package error types.
- A store change lands in `repository/redis` and `repository/memory` together, with a case in `repository/storetest` that both run.
- Pushed state (keys, teams, groups, routes) is a projection of the control plane. Never edit it, merge into it, or give it a TTL.
- The Redis key shapes and the `/grove-admin/*` bodies are the contract with Grove (`agent_sync.py`, `usage_pull.py`). Changing one means changing Grove too.
- Admin bodies and `config.json` decode strictly: an unknown field is refused. A new pushed field or tunable ships in this binary before anything writes it.
- Config is split by lifetime: needs a restart goes in the environment, must not need one goes in `config.json`. Never both.
- One binary, two planes. The tenant stages are never registered on an ingress; do not add a key, team or usage read to the ingress chain.
- Degrade toward serving. An unreadable counter must not refuse traffic; an unreadable key is a 503, never a 401.
- The response stream passes through untouched. Anything that reads it (the usage tee) must not buffer, reorder or modify it.
- Do not add a plugin system, a dependency-injection container, code generation, an interface per service, or a layer over `net/http`. The README lists what is deliberately not here, and why.

## Code Taste

These rules are mandatory for agents changing this repo:

- Choose clean code over clever code.
- Prefer explicit config over implicit behavior.
- Keep functions small. Around 25 lines is a useful target, not a reason to split readable code blindly.
- Keep cyclomatic complexity <= 8
- Keep files between 100 and 500 lines when practical.
- Avoid abbreviations.
- Use the standard library and existing repo helpers before adding custom logic. The module has four direct dependencies; adding a fifth needs a reason the standard library cannot answer.
- Reuse existing patterns. Write as little new code as the change needs.
- Delete before adding when existing code can be simplified.
- Always add or update tests for behavior changes, and make sure they pass.
- Name a test for the behaviour it holds, as a sentence: `TestAPushWithAFieldTheBinaryDoesNotKnowIsRefused`.
- Build the minimum working change, then iterate.
- Put detailed change explanation in commit messages or docs, not inline comments.
- Keep one owner for state that can drift out of sync.
- Keep state scoped. Per-request values live in `middleware.State`; nothing request-scoped is shared between requests.
- Shared state is swapped whole (`atomic.Pointer`) or guarded by a mutex. Never hold a lock across an I/O call.
- Fail loudly near the bug. Do not hide corrupt or partial state behind broad fallbacks.
- Retry only operations that are safe to repeat. A request the upstream may have taken is not one.
- A service is a concrete struct built once at startup. Add an interface only when a second implementation exists.
- Do not split code into more helpers than necessary. A single-use one-liner usually reads better inline.
- Marshal and unmarshal bodies with `sonic`, as `domain/json.go` configures it. `encoding/json` is for `json.RawMessage` and the streaming decoders, the strict admin and config decode among them.
- Log through `slog` with key-value pairs. A log line names a field, never its value, when the value is the caller's content or a credential. The payload log is the one opted-in exception.

## Working Rules

- Do not touch unrelated dirty files.
- Before committing, run what CI runs: `gofmt -l .` (must print nothing), `go vet ./...`, `go test -race ./...`.
- Tests need nothing running: they use `repository/memory`. `internal/transport/http/dataplane_test.go` drives the whole chain against a fake engine; read it first.
- The `live` tests (`go test -tags live ./internal/repository/redis -redis <addr>`) flush the Redis they are given. Point them at a throwaway instance only.
- For bug fixes, identify the root cause before attempting a fix.
- A vendor rewrite goes in only after it was measured through a gateway. Follow "Adding one" in `internal/service/vendor/vendor_quirks.md`, and date the row.
- A rewrite that changes what the model does tells the caller in `X-Grove-Changed`. A field the gateway does not know is forwarded, not dropped.
- Do not tag, release or deploy unless asked. A `v*` tag publishes a release, and Grove drives every deploy.
- Update the relevant `README.md` when changing the relevant code behaviour.

## Commits

- Use a short Conventional Commit subject: `type(scope): lower case`.
- Do not add an AI co-author, session data, or agent data to a commit or a pull request.

## Docs

Keep docs concise and current. Human readers should find the workflow quickly. LLMs should find the source of truth, object boundaries, and safe edit locations without scanning long prose.

The root README holds the architecture, the request path and "Where things live"; each package README holds that package's rules. State what the code does, checked against the code, not what a comment or a commit message says it does.
