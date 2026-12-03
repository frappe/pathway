# pathway: the Grove data plane

## Purpose

pathway is the Grove data plane. It is one Go binary that terminates TLS, authenticates clients, selects an upstream, proxies the request, and meters the cost of the request. It upgrades itself and does not drop a connection. pathway never calls Grove: Grove pushes state to each box and pulls the usage counters.

Main sections:

- [Modes](#modes)
- [Functions](#functions)
- [Requirements](#requirements)
- [Where it sits](#where-it-sits)
- [Design](#design)
- [Layout](#layout)
- [The request path](#the-request-path)
- [Failure behavior](#failure-behavior)
- [Operation](#operation)
- [Validation](#validation)

If you are new to pathway, read [Where it sits](#where-it-sits), then [Design](#design), then [The request path](#the-request-path). Then read [`transport/http/middleware`](internal/transport/http/middleware/README.md) for each stage. If you plan to change something, start from [Layout](#layout). The README of each package holds its rules and procedures.

## Modes

pathway is one binary with two modes. Only the id in the environment selects the mode: if `GROVE_INGRESS_ID` is set, pathway is an ingress. If it is not set, pathway is a gateway.

| Property | Gateway Server | Ingress Server |
|---|---|---|
| Environment variable | `GROVE_GATEWAY_ID`. If it is blank, the short host name is the id. | `GROVE_INGRESS_ID` |
| State that it holds | Keys, teams, groups, routes, usage | Its replica table, session pins and in-flight counts. No tenant state. |
| What it selects | A route: an engine, an ingress, or a vendor | A replica in its own VPC |
| Metering | Yes | No. Usage belongs to a tenant that an ingress cannot see. |

If both ids are set, pathway refuses to start. On an ingress, the tenant stages are not disabled: the ingress chain does not contain them. The admin API of an ingress also does not mount the key, group and usage endpoints. Thus no stage of the default chain on that box reads a key store. The binary registers every stage in both modes, so a `middleware` list in the tunables file can name one.

## Functions

pathway has these functions:

1. It terminates TLS on the HTTPS listener with the certificate on disk. Grove sets the listener to `:443` and installs the fleet wildcard certificate. It reloads the certificate from disk when the file changes. When TLS is on, the HTTP listener (`:80`) answers `/healthz` and redirects everything else to HTTPS.
2. It resolves the client from the bearer token to the key, then to the team, then to the model groups. It refuses a request on the credential, the geography pin, the credit balance, the model grant, or a rate limit.
3. It selects an upstream. For an engine or an ingress, the selection uses these rules:
   - health: healthy rows only, without the rows that passive ejection removed
   - region tier
   - capacity gate
   - session stickiness
   - least in flight

   For a vendor, it selects a row by health and region. Then it takes the next credential of the row in round-robin order.
4. It rewrites the request body where the schema of the endpoint permits a rewrite. It replaces the key of the client with the key of the upstream.
5. It proxies the request and streams the response body to the client as the upstream sent it, with the exceptions in [transport/http/proxy](internal/transport/http/proxy/README.md). It passes only a fixed list of response headers. It reads the usage frame from the response as the response passes.
6. A gateway records the outcome of every hop to an engine or an ingress. It records the tokens and the cost on every request that the upstream took (a 2xx or a 101). This includes a request with a 2xx that was then abandoned or cut short. A refusal, a 5xx, or no answer is not a request.
7. It answers the `/v1/models` of each base and the root `/v1/key/balance` itself.
8. It upgrades its own binary and reloads its own configuration. It does not drop a connection for either.

## Requirements

- Go 1.24.1 or later, to build (`go.mod` names the toolchain `go1.24.1`). sonic/loader does not link on Go 1.24.0.
- Redis: loopback, or the store of the Network. pathway refuses to start if Redis does not answer.
- A listen address: `GROVE_LISTEN_HTTP`, `GROVE_LISTEN_HTTPS`, or both. pathway refuses to start if both are blank.
- A certificate and its key on disk, for the HTTPS listener. If `GROVE_LISTEN_HTTPS`, `GROVE_TLS_CERT` or `GROVE_TLS_KEY` is blank, pathway does not start the HTTPS listener. It then serves everything in clear text on `GROVE_LISTEN_HTTP`.
- An admin token (`GROVE_ADMIN_TOKEN`). pathway refuses to start without it.
- A data token (`GROVE_INGRESS_TOKEN`), for an ingress. pathway refuses to start as an ingress without it.

## Where it sits

This diagram shows Grove, the client, a gateway, an ingress, and the engine boxes:

```
                    ┌──────────────────────────────────────────────┐
                    │  Grove (Frappe control plane)                │
                    │  keys · teams · groups · models · placements │
                    └───────┬──────────────────────────▲───────────┘
   POST /grove-admin/state  │                          │  GET /grove-admin/usage + ack
   every 1 min (hash-gated) │                          │  hourly (drain)
                            ▼                          │
   client ──► gateway DNS ──► ┌───────────────────────────────────┐
              api.<zone>      │  GATEWAY SERVER   (tenant plane)  │
                              │  TLS · auth · quota · route · meter│
                              │  Redis: loopback or Network store  │
                              └────┬──────────────────────┬────────┘
                        direct     │                      │  ingress
                                   ▼                      ▼
                    ┌──────────────────────┐   ┌────────────────────────────┐
                    │  engine box          │   │  INGRESS SERVER (infra)    │
                    │  nginx :443          │   │  picks a replica in its VPC│
                    │  └─ vLLM             │   │  holds NO tenant state     │
                    └──────────────────────┘   └────────┬───────────────────┘
                                                        ▼  private IP
                                               ┌──────────────────────┐
                                               │  engine box · vLLM   │
                                               └──────────────────────┘
```

The diagram does not show a vendor. A gateway also dials a vendor directly: see [Route kinds](#route-kinds).

### Push and pull

Grove is the control plane. Grove pushes its state into the Redis of each box through `/grove-admin/*`. Grove also pulls the usage counters from the box. The gateway never calls Grove.

Between pushes, the gateway works without Grove. If Grove is down, the gateway continues to serve traffic from the last table that Grove pushed.

### Route kinds

There are three route kinds:

- A `direct` row names an engine that the gateway dials itself.
- An `ingress` row names an Ingress Server. The ingress selects one of its own replicas.
- A `provider` row names the API of a vendor. The gateway dials it with a credential of the row, and verifies its certificate.

With an `ingress` row, the replica topology never leaves the VPC of the ingress. A pod that restarts in one region is not visible to a gateway in a different region.

Grove decides which kind a model gets. The gateway only reads `kind`. An empty `kind` means `direct`. One model has `provider` rows only, or rows of the other two kinds only: pathway refuses a push that mixes them for one model.

### Gateway state

The state of a gateway is in one Redis. This is the loopback Redis, or the Gateway Store that the gateways of its Network share. `GROVE_REDIS_ADDR` and `GROVE_REDIS_PASSWORD` give the address and the password.

The contents are of two types:

- Pushed: keys, teams, groups, routes, and the hash of each pushed section.
- Counted on the box: sticky, in-flight, health, usage, spend per key, rate limit counters, and counters per vendor credential.

For each key name and TTL, see [repository/redis](internal/repository/redis/README.md).

On a store, in-flight is one counter for all the gateways of the store. Thus the cap of a replica that the gateways dial directly applies across those gateways.

If the store is dead, its gateways fail closed. No request authenticates, and `/healthz` returns 503 `store unreachable`.

The store must be a single Redis, not a Redis Cluster. Authentication is one script that follows a key to its team and its model groups. The script reads records that the caller does not pass to it by name.

## Design

### Layers

The service has four layers. Imports point inward only:

```
        ┌──────────────────────────────────────────────────────────┐
        │  transport/http        net/http · httputil · crypto/tls   │
        │  ┌────────────────────────────────────────────────────┐   │
        │  │  service          admission · routing · metering    │   │
        │  │                   catalog · transform · provisioning│   │
        │  │                   vendor                            │   │
        │  │  ┌──────────────────────────────────────────────┐   │   │
        │  │  │  domain      PickRoute · Evaluate · ParseUsage│   │   │
        │  │  │              stdlib only. No I/O. No net/http.│   │   │
        │  │  └──────────────────────────────────────────────┘   │   │
        │  └───────────────────▲────────────────────────────────┘   │
        └──────────────────────┼─────────────────────────────────────┘
                               │ interfaces declared here
                    ┌──────────┴──────────┐
                    │  repository         │  ← redis/ and memory/ implement it
                    └─────────────────────┘

        cmd/pathway   the only place that knows all four exist
```

`service` depends on the repository interfaces, and never on an implementation. Thus the arrow from `redis/` points up into `repository`, and not sideways into `service`. This inversion is the only reason that the services are testable.

### Invariants

The design depends on five invariants. `cmd/pathway/architecture_test.go` enforces them. One import statement can break an invariant, and then nothing fails and nothing looks wrong.

| Invariant | What it protects |
|---|---|
| Inside `internal/`, only `transport/**` imports `net/http` or a package below it. | A change of router stays a rewrite of the transport layer. |
| Only `repository/redis` imports `go-redis`. | A change of store stays a change of one folder. |
| `domain` imports nothing from this module, and does no I/O. | The rules can run in a different process. |
| `service` never imports a repository implementation, nor `transport`. | The services stay testable. Test files are exempt, because `memory` exists for them. |
| `repository` imports only `domain`, `repository` and `repository/storetest` from this module. | Imports point inward, also where the compiler does not catch a violation. |

The test for `domain` bans these imports: `net`, `net/http`, `os`, `database/sql`, `log/slog`, and every package of this module.

The invariants are tests and not conventions, because a violation is silent. The service continues to work while it loses the property that made it testable.

### Purpose of each layer

#### `domain`

`domain` holds the rules, without the I/O:

- `PickRoute` gets a slice of routes, the sticky URL and the region. It returns one route and a status. It does not know where the routes come from.
- `Evaluate` gets a key record, a group record, and a model name. It returns a status and a reason.
- `ParseUsage` gets bytes and returns the token counts.

Each hard decision in this service is one of these functions, and each one is a pure function. For this reason, they have the most test cases and the fewest mocks. A pure function also lets a different process run the same rule. An ingress does this, and a remote router can do it.

#### `repository`

`repository` declares what storage must answer, and not how. The interfaces use domain types and plain values. No Redis vocabulary crosses this boundary.

The interfaces are coarse on purpose:

- `Usage.Accrue(ctx, accrual)` takes one `Accrual`. Its `Fields` map is built by the service. The service does not know about `HINCRBY`.
- `InFlight.Counts` takes engine URLs and returns one number for each, not routes.

#### `service`

`service` connects the two inner layers. A service fetches data, applies a domain rule, and acts on the result.

Each service is a plain struct that holds the repositories it needs. pathway constructs each service one time at startup.

Services return `domain.Denial`, which is the one refusal vocabulary. Thus no service defines its own error types for a handler to translate.

#### `transport/http`

`transport/http` holds everything that is HTTP, and nothing else:

- routing
- decoding
- status codes
- TLS
- the reverse proxy
- the signal loop

It is the largest layer, because the framework is there. A large layer is acceptable if no decision is in it.

### Design decisions

| Decision | Alternative not used | Reason |
|---|---|---|
| The repository interfaces are in one `repository` package. | One interface per consumer, as is usual in Go. | There are ten repository interfaces. Each has one production implementation (`redis/`) and one for tests (`memory/`). Interfaces at each consumer would be near-duplicate declarations, and no one place would show the storage contract. |
| Services are concrete structs. | An interface per service. | An interface with one implementation misstates the design. The extension point is the middleware chain. See [Extension points](#extension-points). |
| There is one `middleware.State` per request. | A context key per field. | Each stage reads what the earlier stages wrote, so the data is one record per request. N context keys would be the same object with weaker type safety. |
| The chain is a list of names. | A hardcoded handler tree. | The order is the behavior: `meter` below `route` is necessary for correctness, not a style choice. A list lets a reviewer check the order in one line. |
| The transform registry is separate. | Body rewrites inside middleware. | A transform has a different lifecycle: it is gated per endpoint and reports if it changed something. Thus pathway encodes the body again only after a change. |
| `domain.Denial` is the one error type. | Error types per package. | Each gate already answers with an HTTP status, such as 401, 402, 403, 429, or 503. One `errors.As` at the edge is better than a translation table. |
| The reverse proxy is its own package. | Proxy code inline in the handler. | It owns a transport pool and a response tee, which are state with a lifecycle. It is also the only part that would change fully for HTTP/3. |
| Configuration is split by lifetime. | One configuration file, or all values in the environment. | Identity needs a restart, and tunables must not. Thus the location of a value tells you if a change needs a restart. |

### Extension points

To extend this service, use one of three extension points. The need decides which one, not preference.

| Extension point | When to use it | Cost |
|---|---|---|
| Middleware | The code needs the HTTP request or response: headers, body, timing, or the ability to refuse. | One file, one `Register`, and a name in the chain. |
| Transform | The code rewrites the request body for specific endpoints. | One file, one `Register`, and a name in the list. |
| Repository implementation | The code changes where data is stored, not what occurs. | One folder and one line in `main.go`. |

To select one, ask this question: must the code be on the request path, or is it a destination for data?

For example, metering already receives everything that a usage row contains. Thus an archive of usage in SQLite is a repository, not a middleware. A middleware there would derive the same record from `State` again. Then two places would know how to read the record.

### What is not included

pathway does not have these things:

- a plugin system
- a dependency-injection container
- code generation
- an `interface{}` registry of everything

An extension is a compiled-in file plus a name in a list. That is sufficient for a service whose extensions ship in the same binary.

There is no abstraction over HTTP. `transport/http` can have the shape of net/http. A framework-agnostic layer in front of it would give portability that nobody needs. It would also make each reader learn a second vocabulary.

There is no metrics surface. The logs record what a request did and why. See [Logs](#logs). If someone wants a Prometheus surface, it is a middleware.

### Logs

The access log records what a request did. The process log records why.

| Log | Destination | Level |
|---|---|---|
| Process log | stdout, as JSON lines | `log_level` of the tunables file |
| Error log | The file in `GROVE_ERROR_LOG`. It gets a copy of each process log record at Warn or higher. | Fixed at Warn |
| Access log | The file in `GROVE_ACCESS_LOG`. If the variable is blank, the lines go to the process log. | Fixed at Info for the file |
| Payload log | The file in `GROVE_PAYLOAD_LOG`. If the variable is blank, pathway writes no payload log. | Fixed at Info |

The level of the error log is fixed. Thus a change of the process log level during a failure investigation never changes what `error.log` holds.

pathway opens a log file again after logrotate renames it.

Each log writes its `level` in lower case: `debug`, `info`, `warning`, `error`. The log store that receives the log files uses the same names. pathway does not write `WARN` as slog does, because that log store refuses a full batch for a level that it does not name.

### State ownership

Each piece of state that can drift has one owner.

| State | Location | Lifetime | Owner |
|---|---|---|---|
| `middleware.State` | The request context | One request | The chain |
| Identity, decision, usage line | Inside that `State` | One request | The stage that wrote it |
| Resolved tunables | `config.Live` | Until SIGUSR1 | `built.reload` |
| The middleware chain | An `atomic.Pointer` in `Server` | Until SIGUSR1 | `Server.SetChain` |
| Transport pool | `proxy.Proxy` | Until a reload that changes a tunable | `Proxy.Reconfigure` |
| Certificate | `certLoader` | Until the mtime of the file changes | The loader |
| Sticky, in-flight, health, rate limit counters | The Redis of the box | The TTL of each key. See [repository/redis](internal/repository/redis/README.md). | This box, or the gateways of its store |
| Usage | The Redis of the box | Until Grove acknowledges the usage drain, plus `usage_retention` | This box, or the gateways of its store |
| Spend of each key | Fields on the `key:` hash | The budget window of the key | This box. Grove corrects it through `/grove-admin/spend-adjust`. |
| Keys, teams, groups, routes | The Redis of the box | Until the next push | Grove |

The last row is the most important. Everything that Grove pushes is a projection of the state of Grove. The gateway never edits a pushed field, never merges into it, and never treats a local change as authoritative.

The state that the gateway owns is of three types:

- Rebuilt from traffic: sticky, in-flight, health, rate limit counters.
- Drained by a usage pull: usage.
- Counted on the box and read by Grove: the spend of each key (`/grove-admin/spent`).

### Concurrency

net/http gives one goroutine per request. The goroutines share these items:

- `config.Live`: an `atomic.Pointer` that is swapped as a whole. A request that started with the old values finishes with them, which is correct for every tunable here.
- The middleware chain: one `atomic.Pointer[http.Handler]`. Thus a reload never builds the mux again and never interrupts a request in the middle of the chain.
- `transform.Chain`: an `RWMutex`. Each request reads it, and a reload replaces its contents in place. Thus the pointer that the middleware holds stays valid across a reload.
- The transport pool: an `RWMutex` with a double-checked insert. `Reconfigure` replaces the pool as a whole, so in-flight requests finish on the transport that they started with.
- The connection drain flag: an `atomic.Bool`.
- Redis: `go-redis` pools the connections. Each multi-key read is a pipeline or one script. The usage write is one script, so a usage drain never sees half of a request.

The usage write also stamps the bucket with the team that the record of the key names at that time. If a bucket has the stamp of a different team, the same write first sets that bucket aside. Thus a request belongs fully to the old team or fully to the new team, whatever a push did to the key. The same script adds the cost to the spend of the key.

The request path holds no lock across an I/O call, with one exception: each log file has a mutex around its write. The usage spool holds one mutex across its file I/O and across a replay pass, which calls the store. A request reaches that mutex only when its usage write fails. Requests do not share a request-scoped value.

### Benefits of the layers

The layers give three benefits:

1. The decisions are testable without Redis. `PickRoute` and `Evaluate` are pure functions, and the layers make them reachable without a live store. The services have tests through `repository/memory`.
2. The data path is testable without nginx. One `httptest` case checks that a stream reaches the client unbuffered.
3. Change arrives at the extension points. A change such as SQLite for usage, the offload of routing, or a configuration file uses one of the three extension points. It does not touch `domain` or `service`.

## Layout

| Question or topic | Code | Documentation |
|---|---|---|
| Which engine gets this request? | `PickRoute` in `domain/route.go` | [service/routing](internal/service/routing/README.md) |
| Engine routing and vendor routing | `service/routing/engine.go`, and `service/routing/vendor.go` with the key ring. The credential of the hop: `engine.go` and `vendor.go` in `transport/http/middleware/`. | [service/routing](internal/service/routing/README.md) |
| What a vendor reads differently | `service/vendor/`. See [Vendor types](#vendor-types). | [service/vendor](internal/service/vendor/README.md), [vendor_quirks.md](internal/service/vendor/vendor_quirks.md) |
| Body rewrites before the request goes to an upstream | `service/transform/` | [service/transform](internal/service/transform/README.md) |
| Can this client use this model? | `CanUse` and `Evaluate` in `domain/access.go` | [service/admission](internal/service/admission/README.md) |
| Which models does this client see? | `service/catalog/catalog.go`, `transport/http/models.go` | [transport/http](internal/transport/http/README.md) |
| Rate limits | `domain/limit.go`, `repository/redis/limits.go` | [Rate limiting](internal/service/admission/README.md#rate-limiting) |
| How many tokens did the request use, and what did it cost? | `ParseUsage` in `domain/usage.go`, `Cost` in `domain/price.go` | [service/metering](internal/service/metering/README.md) |
| Is this target broken? | `domain/health.go` | [Passive ejection](internal/service/routing/README.md#passive-ejection) |
| What does Redis contain? | `repository/redis/`: every key name and TTL | [repository/redis](internal/repository/redis/README.md) |
| What Grove pushes and pulls | `service/provisioning/`, `transport/http/admin.go` | [service/provisioning](internal/service/provisioning/README.md) |
| The request pipeline | `GatewayChain` and `IngressChain` in `transport/http/middleware/middleware.go`. The stages are in `builtin.go` and in the files of their names. | [transport/http/middleware](internal/transport/http/middleware/README.md) |
| The reverse proxy | `transport/http/proxy/` | [transport/http/proxy](internal/transport/http/proxy/README.md) |
| Endpoints, headers, signals | `server.go`, `admin.go`, `listeners.go` and `lifecycle.go` in `transport/http/` | [transport/http](internal/transport/http/README.md) |
| The form of a refusal | `transport/respond/` | [Status vocabulary](internal/transport/respond/README.md) |
| Tunables and environment | `config/` | [config](internal/config/README.md) |
| Shutdown, connection drain, binary upgrade | `transport/http/lifecycle.go` | [Signals](internal/transport/http/README.md#signals) |
| How a reload reaches the running state | `built.reload` in `cmd/pathway/main.go` | [config](internal/config/README.md) |
| Logs | `observability/log.go`, `observability/fanout.go` | [Logs](#logs) |
| The in-memory store for tests | `repository/memory/`, and `repository/storetest/` which runs one test suite against both stores | |

### Vendor types

`service/vendor/` holds one type per upstream. Each type is in the file that has its name: `openai.go`, `deepseek.go`, `baseten.go`, `morph.go`, `anthropic.go`, `engine.go`. Each type embeds `base` (`base.go`) and overrides what the upstream does differently. `body.go` holds the helpers that the rewrites share.

The types are behind the `Vendor` interface in `vendor.go`. The interface has these methods:

- `Headers`
- one method per rewrite: six on the OpenAI chat shape (`Chat`) and four on the Anthropic messages shape (`Messages`)
- `CacheKey` and `MetadataCacheKey`
- `UsagePerChunk`, `DroppedFields`, `Quirks`
- `Answered`
- `Peeks`
- `Classify`
- `Relay`

## The request path

```
client
  │ TLS, HTTP/2
  ▼
recover → accesslog → drain → auth → quota → body → modelaccess → payloadlog → route → meter → fallback → retry → transform → upstreamauth
  │
  ▼
proxy ──► engine, or ingress ──► engine, or vendor
```

This is the chain of a gateway. The chain of an ingress is `recover → accesslog → drain → ingressauth → pick → upstreamauth`.

For each stage, and what it reads and writes, see [transport/http/middleware](internal/transport/http/middleware/README.md).

### Layers for one request

This table shows what each layer does for one `POST /openai/v1/chat/completions` that an engine serves:

| Step | Layer | What it does |
|---|---|---|
| 1 | `transport/http` | Does the TLS handshake. `ServeMux` matches the host and the path. |
| 2 | `middleware/auth` | Reads the `Authorization` header, or `x-api-key`. |
| 3 | `service/admission` | `Identify` does one store read. |
| 4 | `repository/redis` | Runs one script: `HGETALL key:…`, then its `team:…`, then each `model_group:…` that the key names. |
| 5 | `middleware/quota` | Calls `GeographyDenial` and `ExhaustedDenial` of `domain` on the key record. No I/O. |
| 6 | `middleware/body` | Does a bounded read, decodes the JSON, and gets the model. |
| 7 | `middleware/modelaccess` | `Authorize` calls `Evaluate` of `domain`: pure, no I/O. Then `Admit` counts the rate limits: one store call, or none for a key without a limit. |
| 8 | `service/routing` | `Pick` reads the route table. Then one store call reads the session pin, the in-flight counts, and the failure counts. |
| 9 | `domain` | `PickRoute`: pure again. It applies health, region, capacity, stickiness, and least in flight. |
| 10 | `service/routing` | Pins the session, if the request has one, and claims the slot. |
| 11 | `middleware/transform` | Rewrites the body. Encodes it again if it changed. |
| 12 | `middleware/upstreamauth` | Removes the credential of the client and sets the key of the engine. |
| 13 | `transport/http/proxy` | Forwards the request, streams the response back, and reads the usage frame. |
| 14 | `middleware/meter` (deferred) | Releases the slot. Records the usage and the outcome. |

The table omits the stages that only wrap this request: `recover`, `accesslog`, `drain`, `payloadlog`, `fallback`, `retry`.

The table shows two things:

- The decisions (steps 5, 7 and 9) are pure functions over data that a different layer fetched. For this reason, they are the parts with real test coverage.
- The `service`, `domain` and `repository` steps do not know that the request uses HTTP.

## Failure behavior

The general rule: if a dependency fails, continue to serve where possible. A gateway that refuses traffic because it cannot read a counter changes one broken dependency into an outage.

| What fails | Status or log marker | What pathway does |
|---|---|---|
| Redis is unreachable at startup | None | pathway refuses to start. [Details](#store-failures) |
| A `key:`, `team:` or `model_group:` read fails | 503 `key store error` or `group store error` | pathway returns 503, never 401. [Details](#store-failures) |
| The route table read fails | 503 `model unavailable` | pathway returns 503. [Details](#store-failures) |
| The rate limit count fails | 503 `limit store error` | pathway returns 503. Only a key under a limit makes this call. [Details](#store-failures) |
| The read of the session pin, the in-flight counts and the failure counts fails | None | Each count reads 0, and pathway ejects no target. The selection becomes first-healthy. [Details](#store-failures) |
| A session pin write or an in-flight claim fails | None | The request continues. [Details](#store-failures) |
| The usage write fails | None | The request stays successful, and its usage goes to the spool. [Details](#store-failures) |
| The engine is dead | 502 `upstream unavailable` | The hop counts against the target. [Details](#upstream-failures) |
| The engine accepts the connection but sends no headers | 504 `upstream timed out` | pathway stops the wait after `upstream_read_timeout`. [Details](#upstream-failures) |
| The upstream goes silent after its headers | `cut=upstream_idle` | pathway cuts the response after `upstream_read_timeout` of silence. [Details](#upstream-failures) |
| The body of the upstream breaks off | `cut=upstream` | The hop counts against the target. [Details](#upstream-failures) |
| An HTTP/2 upstream connection dies without a close | 502 `upstream unavailable` | pathway pings the connection, then closes it. [Details](#upstream-failures) |
| The client leaves before the upstream answers | 499 `cut=client_left` | pathway cancels the upstream call immediately. [Details](#client-failures) |
| The client leaves before a hop, and its cancel fails a store read | 499 `failure_class=cancelled`, `reason=client closed request` | The access line shows 499, not 503. [Details](#client-failures) |
| The client leaves in the middle of a response | `cut=client_left` | pathway cancels the upstream call immediately. [Details](#client-failures) |
| The client stops reading a response | `cut=client_left` | pathway cancels the upstream call after `upstream_read_timeout`. [Details](#client-failures) |
| The client sends its body too slowly | 408 | pathway returns 408 after 60 seconds. [Details](#client-failures) |
| Every replica is full | 429 | pathway waits up to `capacity_wait`, then returns 429. [Details](#full-replicas) |
| The model has no route with a pricing | 503 `model unavailable` | pathway returns 503. |
| No route of the model is healthy | 503 `no healthy server for model` | pathway returns 503. |
| Grove is down | None | Nothing changes. The gateway serves the last table that Grove pushed, with no time limit. |
| The tunables file is bad at a reload | One error line | pathway keeps the running configuration. The error line gives the reason. |
| The tunables file is bad at startup | None | pathway refuses to start. A missing file is not an error: pathway uses the defaults. |
| A new binary does not start | One error line | The old process continues to serve. The upgrade has no effect. |
| The certificate file is unreadable after startup | One warning line | pathway continues to serve the certificate that is already in memory. |
| The certificate file is unreadable at startup | None | pathway refuses to start. |
| pathway uses more memory than the `MemoryMax` of the unit | None | The kernel kills pathway, and systemd starts it again 2 seconds later. [Details](#out-of-memory) |

For the meaning of each status and the form of a refusal, see [Status vocabulary](internal/transport/respond/README.md).

### Store failures

- Redis is unreachable at startup: pathway refuses to start, because a gateway that cannot read its keys serves nothing. If pathway found the failure on the first customer request, the failure would look like a routing fault.
- A `key:`, `team:` or `model_group:` read fails: the status is 503, never 401. A message that says "we cannot read your key" must not make someone rotate a credential that was correct.
- The route table read fails: pathway returns 503 `model unavailable`, the same answer as for a model with no route.
- The rate limit count fails: pathway returns 503 `limit store error`. pathway does not let a request through when it cannot count the request against its limit.
- The read of the session pin, the in-flight counts and the failure counts fails: these three come from one store call. Each count reads 0, so the selection becomes first-healthy. Each route stays as Grove pushed it, because pathway ejects no target. Balancing and ejection are optimizations on a table that is already correct.
- A session pin write fails: the result is one cold prefix cache, not a wrong answer.
- An in-flight claim fails: the engine is counted one request too low. pathway does not refuse a request because of a counter.
- The usage write fails: the request already succeeded, so pathway does not fail it afterward. Its usage goes to the [spool](internal/service/metering/README.md#the-spool) and arrives when the store answers again. The spend of the key also did not move, so the credit gate is loose by that request until then. An ingress does not meter and has no spool.

### Upstream failures

A hop counts against its target only when the target is an engine or an ingress. pathway keeps no failure count for a vendor.

- The engine is dead: pathway returns 502 `upstream unavailable`, and the hop counts against the target. After three such hops in a row, the target leaves rotation. A hop that succeeds clears the count, and the count expires 60 seconds after the last failure.
- The engine accepts the connection but sends no headers: pathway returns 504 `upstream timed out` after `upstream_read_timeout`. A dial that times out (10 seconds) is also a 504. The hop counts against the target.
- The upstream goes silent after its headers: pathway cuts the response after `upstream_read_timeout` of silence and records `cut=upstream_idle`. The hop counts against the target. An event stream ends in an `upstream went silent` error event. For any other body, pathway aborts the response, and the client gets an incomplete body. pathway never cuts a stream that continues to send data, however long it runs.
- The body of the upstream breaks off: pathway records `cut=upstream`, and the hop counts against the target. An event stream ends in an `upstream broke off the stream` error event. For any other body, pathway aborts the response, and the client gets an incomplete body.
- An HTTP/2 upstream connection dies without a close: pathway pings the connection after 15 seconds with nothing received, and closes it 90 seconds later. A request that waits on the connection gets 502 `upstream unavailable` and counts against the target. The next request dials a new connection.

### Client failures

- The client leaves before the upstream answers: pathway cancels the upstream call immediately. The access line shows 499 and `cut=client_left`. The hop does not count against the target.
- The client leaves before a hop, and its cancel fails a store read: the access line shows 499, `failure_class=cancelled`, and `reason=client closed request`. It does not show the 503 that the failed read would give. `error.log` still names the read. A 503 that pathway decided (no placement, none healthy) stays a 503, and so does a store that failed on its own. In neither case does pathway try a fallback for a client that left.
- The client leaves in the middle of a response: pathway cancels the upstream call immediately and records `cut=client_left`. pathway meters what the upstream reported until then, and does not meter the remainder.
- The client stops reading a response: when the client takes nothing for `upstream_read_timeout`, pathway cancels the upstream call and records `cut=client_left`. The hop does not count against the target. If the client comes back to an event stream, the stream ends in a `client stopped reading the stream` error event. The request ends when the connection of the client ends.
- The client sends its body too slowly: pathway returns 408 when 60 seconds pass without the part that `body` reads. pathway routes nothing and bills nothing.

### Full replicas

If every replica is full, pathway waits up to `capacity_wait` and then returns 429 `every replica of <model> is at capacity`. The default `capacity_wait` is 0, so the default is a 429 immediately. The status is different from 503 on purpose, because the model is up. During the wait, pathway reads the in-flight counts every 50 milliseconds. It claims nothing and bills nothing.

### Out of memory

If pathway uses more memory than the `MemoryMax` of the unit, the kernel kills pathway inside its own cgroup. systemd starts pathway again 2 seconds later. Live streams drop, and the remainder of the box is not affected. Without a cap, the full box runs out of memory and the kernel selects which process dies. For the limits, see [Memory limits](#memory-limits).

## Operation

### Run pathway locally

To run pathway against a real Redis, start Redis and pathway:

```sh
redis-server --port 6399 --save '' --daemonize yes
GROVE_ADMIN_TOKEN=tok GROVE_GATEWAY_ID=gw-dev \
GROVE_REDIS_ADDR=127.0.0.1:6399 GROVE_LISTEN_HTTP=127.0.0.1:8080 \
go run ./cmd/pathway
```

Seed the state through the admin endpoints of each section. Grove itself pushes all sections in one `POST /grove-admin/state`. Then send a request:

```sh
curl -XPUT localhost:8080/grove-admin/groups -H 'X-Grove-Admin-Token: tok' \
  -d '{"groups":[{"name":"acme","models":"qwen3-4b"}]}'
curl -XPUT localhost:8080/grove-admin/keys -H 'X-Grove-Admin-Token: tok' \
  -d "{\"keys\":[{\"key_hash\":\"$(printf gr_demo | sha256sum | cut -d' ' -f1)\",\"prefix\":\"dev\",\"team\":\"you\",\"group\":\"acme\",\"status\":\"active\",\"budget\":1000000000}]}"
curl -XPUT localhost:8080/grove-admin/routes -H 'X-Grove-Admin-Token: tok' \
  -d '{"routes":{"qwen3-4b":[{"engine_url":"http://127.0.0.1:8000","internal_key":"k","healthy":true,"deployment":"MD-1","kind":"direct","pricing":{"id":"price-1","rates":{"prompt_tokens":1000,"completion_tokens":2000},"counters":[{"name":"prompt_tokens","divisor":1},{"name":"completion_tokens","divisor":1}]}}]}}'

curl localhost:8080/openai/v1/chat/completions -H 'Authorization: Bearer gr_demo' \
  -d '{"model":"qwen3-4b","messages":[]}'
redis-cli -p 6399 HGETALL "usage:dev:$(date -u +%F)"
```

The seed must hold two values, or pathway refuses the request before it dials the engine:

- `budget` on the key, in nano-USD. Here it is 1 USD. Without it, pathway returns 402 `key credits exhausted`.
- `pricing` on the route, with an `id` and a `counters` table. Without it, pathway returns 503 `model unavailable`. The cost of a counter is its amount multiplied by its rate (nano-USD) and divided by its `divisor`.

The usage of a key is in one hash per UTC day: `usage:<prefix>:<YYYY-MM-DD>`.

If nothing listens on `:8000`, the chat request is a 502 and nothing accrues. This is the correct behavior, and it is useful to see it one time. A request that nobody served is not a request of the client, and the failure counts against the target.

For token counts, point `engine_url` at a real vLLM. The tests in `dataplane_test.go` do the same against a fake vLLM.

### Build a binary locally

This is the release build without the tag. Thus you ship what CI would ship:

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
  -ldflags "-s -w -X main.version=dev-$(git rev-parse --short HEAD)" \
  -o dist/pathway-linux-amd64 ./cmd/pathway
./dist/pathway-linux-amd64 --version    # dev-<sha>
```

The binary is static (`CGO_ENABLED=0`), so it runs on any Linux box, whatever its libc. Use `GOARCH=arm64` for a Graviton front box. Without `-X main.version`, the binary reports plain `dev`.

### Release

A tagged version publishes a static binary for `linux/amd64` and for `linux/arm64`, plus a `sha256sums.txt`. The build uses `CGO_ENABLED=0` and `-trimpath`. A push of a `v*` tag releases that commit.

For a different branch or a different name, dispatch the same workflow:

```sh
gh workflow run release.yml -f ref=dialect -f tag=dialect-2026-09-15   # add -R owner/fork for a fork
```

The workflow builds `ref`, creates `tag` on that commit, and publishes the same assets as a pre-release. To let the release become Latest, pass `-f prerelease=false`.

A fork must enable Actions one time. The releases of a fork must be public, because boxes download them without authentication.

### Deploy

Grove deploys pathway with its `deploy_agent.yml` play, which uses the `install_gateway_agent` role:

1. The role downloads the release asset for the architecture of the box and checks it against `sha256sums.txt`.
2. The play writes `/etc/pathway/agent.env` and `/etc/pathway/config.json`.
3. The play installs the binary to `/usr/local/bin/pathway`.
4. systemd runs pathway as the unprivileged user `frappe`, with `PIDFile=/run/pathway/pathway.pid` inside `RuntimeDirectory=pathway`. The provision play installs the unit.

The PID changes on an upgrade. systemd follows the child process through the PID file that tableflip writes in that directory (`GROVE_PID_FILE`). The other method is `Type=notify` with `NotifyAccess=all`.

Each type of change has its own action:

| Change | Action | Effect |
|---|---|---|
| New binary | Copy the binary, then `systemctl reload` (SIGHUP). | No connection drops. |
| Changed tunable | Write `config.json`, then send SIGUSR1. | No restart. |
| Changed `agent.env` | Restart. systemd reads `agent.env` only when it starts the unit, and a child process that SIGHUP starts copies the environment of its parent. | This is the only case with a connection drain, and it is rare. |
| Renewed certificate | Copy the file. | Nothing else is necessary, because the loader checks the mtime of the file. |

To deploy a release from Grove:

1. In Grove Settings, set **Pathway Repo**.
2. Create a Pathway Update. Set **Release** to the release tag, for example `v0.0.5`.
3. Select **Gateways**, **Ingresses**, or both.
4. Click **Start**.

The Pathway Update deploys one server at a time, ingresses first, and stops at the first failure.

### Dev deploy

A dev deploy ships a build from your machine instead of a release. It uses the same play and the same tracking, which is an Ansible Play under the Gateway Server. Run this command from the Grove bench root:

```sh
bench --site grove.localhost execute frappe.enqueue_doc --kwargs \
  '{"doctype":"Gateway Server","name":"gw1-ap-south-1","method":"_deploy_agent","now":True,"agent_binary":"/abs/path/to/pathway-linux-amd64"}'
```

`agent_binary` is an extra-var of the `install_gateway_agent` role of Grove. If it is set, the role copies that file to the box in place of the checksummed download. Nothing else in the deploy changes:

- Grove still writes `agent.env` and `config.json` in full from the document.
- The binary arrives with a `systemctl reload` (SIGHUP), unless `agent.env` changed.

The Setup job (`provision`) also accepts `agent_binary`, for a box that also needs the unit. `now: True` runs the job in this process and not in the queue, so a worker with stale code cannot interfere. Only the Gateway Server jobs accept `agent_binary`. The Ingress Server jobs do not.

The document continues to report its **Pathway Version**. A box on a dev build shows that release until the next **Deploy Agent** click installs that release again. This is intended: a dev deploy is a temporary state, and **Deploy Agent** ends it.

### Memory limits

The memory limits are in the systemd unit, not in this code. Grove writes a drop-in with `MemoryMax`, and with `GOMEMLIMIT` at 90% of `MemoryMax`. Thus the garbage collector works harder before the kernel kills a process.

A change of `MemoryMax` applies to the running process. `GOMEMLIMIT` is an environment value, and a child process that SIGHUP starts copies the environment of its parent. Thus pathway reads a changed `GOMEMLIMIT` only at a full restart.

During a handover, the parent process in connection drain shares the cgroup with the child process. Each process has its own 90% limit.

## Validation

```sh
go build ./... && go vet ./... && go test ./...
go test -race ./internal/transport/http
```

These commands need no running service:

- `repository/memory` is an in-memory store that behaves as a real store does. `repository/storetest` runs the same contract against both stores.
- `internal/transport/http/dataplane_test.go` runs the full chain against a fake vLLM through `httptest`.

The tests that use a real Redis have the build tag `live`, and they flush the database that they use. See [repository/redis](internal/repository/redis/README.md).

CI runs `gofmt -l .`, `go vet ./...` and `go test -race ./...`.

Read `dataplane_test.go` first, because it shows the request as the engine receives it.

`cmd/pathway/architecture_test.go` enforces the layer rules. See [Invariants](#invariants).
