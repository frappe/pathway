# pathway: the Grove data plane

## Purpose

pathway is the Grove data plane. It is one Go binary that terminates TLS, authenticates clients, selects an engine, proxies the request, and meters the cost of the request. It upgrades itself and does not drop a connection. pathway never calls Grove: Grove pushes state to each box and pulls the usage counters.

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

pathway is one binary with two modes. Only the id in the environment selects the mode.

| Property | Gateway Server | Ingress Server |
|---|---|---|
| Environment variable | `GROVE_GATEWAY_ID` | `GROVE_INGRESS_ID` |
| State that it holds | Keys, groups, usage | No tenant state |
| What it selects | A route (a network or an engine) | A replica in its own VPC |
| Metering | Yes | No. Usage belongs to a tenant that an ingress cannot see. |

If both ids are set, pathway refuses to start. On an ingress, the tenant stages are not disabled: pathway never registers them. Thus no handler on that box can read a key store, even if a push delivers one to it.

## Functions

pathway has these functions:

1. It terminates TLS on `:443` with the fleet wildcard certificate. It reloads the certificate from disk when the file changes. It redirects `:80`.
2. It resolves the client from the bearer token to the key, then to the team, then to the model groups. It refuses a request on the credential, the credit balance, or the model grant.
3. It selects an engine. The selection uses these rules:
   - region tier
   - capacity gate
   - session stickiness
   - least in flight
4. It rewrites the request body where the schema of the endpoint permits a rewrite. It replaces the key of the client with the key of the engine.
5. It proxies the request and streams the response to the client without a change. It reads the usage frame from the response as the response passes.
6. It records the outcome of the hop on every request. It records the tokens on every request that the upstream took. This includes a request with a 2xx that was then abandoned or cut short. A refusal, a 5xx, or no answer is not a request.
7. It answers the `/v1/models` of each base and the root `/v1/key/balance` itself.
8. It upgrades its own binary and reloads its own configuration. It does not drop a connection for either.

## Requirements

- Go 1.24.1 or later, to build. sonic/loader does not link on Go 1.24.0.
- Redis: loopback, or the store of the Network.
- A certificate on disk.
- An admin token. pathway refuses to start without it.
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
                    │  nginx :80           │   │  picks a replica in its VPC│
                    │  └─ vLLM             │   │  holds NO tenant state     │
                    └──────────────────────┘   └────────┬───────────────────┘
                                                        ▼  private IP
                                               ┌──────────────────────┐
                                               │  engine box · vLLM   │
                                               └──────────────────────┘
```

### Push and pull

Grove is the control plane. Grove pushes its state into the Redis of each box through `/grove-admin/*`. Grove also pulls the usage counters from the box. The gateway never calls Grove.

Between pushes, the gateway works without Grove. If Grove is down, the gateway continues to serve traffic from the last table that Grove pushed.

### Route kinds

There are two route kinds:

- A `direct` row names an engine that the gateway dials itself.
- An `ingress` row names an Ingress Server. The ingress selects one of its own replicas.

With an `ingress` row, the replica topology never leaves the VPC of the ingress. A pod that restarts in one region is not visible to a gateway in a different region.

Grove decides which kind a model gets. The gateway only reads `kind`. An empty `kind` means `direct`.

### Gateway state

The state of a gateway is in one Redis. This is the loopback Redis, or the Gateway Store that the gateways of its Network share. `GROVE_REDIS_ADDR` and `GROVE_REDIS_PASSWORD` give the address and the password.

The contents are of two types:

- Pushed: keys, groups, routes.
- Derived: sticky, in-flight, health, usage.

On a store, in-flight is one counter for all the gateways of the store. Thus the cap of a replica that the gateways dial directly applies across those gateways.

If the store is dead, its gateways fail closed. No request authenticates, and `/healthz` reports the failure.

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
| Only `transport/http/**` imports `net/http`. | A change of router stays a rewrite of one package. |
| Only `repository/redis` imports `go-redis`. | A change of store stays a change of one folder. |
| `domain` imports nothing from this module, and does no I/O. | The rules can run in a different process. |
| `service` never imports a repository implementation. | The services stay testable. Tests are exempt, because `memory` exists for them. |
| `repository` knows domain types and nothing else. | Imports point inward, also where the compiler does not catch a violation. |

The invariants are tests and not conventions, because a violation is silent. The service continues to work while it loses the property that made it testable.

### Purpose of each layer

#### `domain`

`domain` holds the rules, without the I/O:

- `PickRoute` gets a slice of routes and returns one route. It does not know where the routes come from.
- `Evaluate` gets a key record, a group record, and a model name. It returns a status.
- `ParseUsage` gets bytes.

Each hard decision in this service is one of these functions, and each one is a pure function. For this reason, they have the most test cases and the fewest mocks. A pure function also lets a different process run the same rule. An ingress does this, and a remote router can do it.

#### `repository`

`repository` declares what storage must answer, and not how. The interfaces use domain types and plain values. No Redis vocabulary crosses this boundary.

The interfaces are coarse on purpose:

- `Usage.Accrue(ctx, accrual)` takes one `Accrual`. Its `Fields` map is built by the service. The service does not know about `HINCRBY`.
- `InFlight.Counts` returns numbers, not routes. The repository does not know what a Route is.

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
| The repository interfaces are in one `repository` package. | One interface per consumer, as is usual in Go. | There are ten repositories with one implementation each. Interfaces at each consumer would be ten near-duplicate declarations, and no one place would show the storage contract. |
| Services are concrete structs. | An interface per service. | An interface with one implementation misstates the design. The extension point is the middleware chain. See [Extension points](#extension-points). |
| There is one `middleware.State` per request. | A context key per field. | Each stage reads what the earlier stages wrote, so the data is one record per request. N context keys would be the same object with weaker type safety. |
| The chain is a list of names. | A hardcoded handler tree. | The order is the behavior: `meter` below `route` is necessary for correctness, not a style choice. A list lets a reviewer check the order in one line. |
| The transform registry is separate. | Body rewrites inside middleware. | A transform has a different lifecycle: it is gated per endpoint and reports if it changed something. Thus pathway encodes the body again only after a change. |
| `domain.Denial` is the one error type. | Error types per package. | Each gate already uses 401, 403, 429, or 503. One `errors.As` at the edge is better than a translation table. |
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

pathway also copies warnings and higher levels into `error.log`. The level of `error.log` is fixed at Warn. Thus a change of the process log level during a failure investigation never changes what `error.log` holds.

Each log writes its `level` in lower case: `debug`, `info`, `warning`, `error`. The log store that receives the log files uses the same names. pathway does not write `WARN` as slog does, because that log store refuses a full batch for a level that it does not name.

### State ownership

Each piece of state that can drift has one owner.

| State | Location | Lifetime | Owner |
|---|---|---|---|
| `middleware.State` | The request context | One request | The chain |
| Identity, decision, usage line | Inside that `State` | One request | The stage that wrote it |
| Resolved tunables | `config.Live` | Until SIGUSR1 | `built.reload` |
| The middleware chain | An `atomic.Pointer` in `Server` | Until SIGUSR1 | `Server.SetChain` |
| Transport pool | `proxy.Proxy` | Until a tunable changes | `Proxy.Reconfigure` |
| Certificate | `certLoader` | Until the mtime of the file changes | The loader |
| Sticky, in-flight, health, usage | The Redis of the box | From minutes to one usage pull cycle | This box, or the gateways of its store |
| Keys, groups, routes | The Redis of the box | Until the next push | Grove |

The last row is the most important. Everything that Grove pushes is a projection of the state of Grove. The gateway never edits it, never merges into it, and never treats a local change as authoritative.

The state that the gateway owns is of two types:

- Derivable: in-flight, health.
- Drained by a usage pull: usage.

### Concurrency

net/http gives one goroutine per request. The goroutines share these items:

- `config.Live`: an `atomic.Pointer` that is swapped as a whole. A request that started with the old values finishes with them, which is correct for every tunable here.
- The middleware chain: one `atomic.Pointer[http.Handler]`. Thus a reload never builds the mux again and never interrupts a request in the middle of the chain.
- `transform.Chain`: an `RWMutex`. Each request reads it, and a reload replaces its contents in place. Thus the pointer that the middleware holds stays valid across a reload.
- The transport pool: an `RWMutex` with a double-checked insert. `Reconfigure` replaces the pool as a whole, so in-flight requests finish on the transport that they started with.
- The connection drain flag: an `atomic.Bool`.
- Redis: `go-redis` pools the connections. Each multi-key read is a pipeline or one script. The usage write is a transaction, so a usage drain never sees half of a request.

The usage write also stamps the bucket with the team that the record of the key names at that time. If a bucket has the stamp of a different team, the same write first sets that bucket aside. Thus a request belongs fully to the old team or fully to the new team, whatever a push did to the key.

No code holds a lock across an I/O call. Requests do not share a request-scoped value.

### Benefits of the layers

The layers give three benefits:

1. The decisions are testable without Redis. `PickRoute` and `Evaluate` are pure functions, and the layers make them reachable without a live store. The services have tests through `repository/memory`.
2. The data path is testable without nginx. One `httptest` case checks that a stream reaches the client unbuffered.
3. Change arrives at the extension points. A change such as SQLite for usage, the offload of routing, or a configuration file uses one of the three extension points. It does not touch `domain` or `service`.

## Layout

| Question or topic | Code | Documentation |
|---|---|---|
| Which engine gets this request? | `PickRoute` in `domain/route.go` | [service/routing](internal/service/routing/README.md) |
| Engine routing and vendor routing | Routing: `service/routing/engine.go`, `service/routing/vendor.go`. Authentication and key ring: `transport/http/middleware/engine.go`, `vendor.go`. | [service/routing](internal/service/routing/README.md) |
| What a vendor reads differently | `service/vendor/`. See [Vendor types](#vendor-types). | [service/vendor](internal/service/vendor/README.md), [vendor_quirks.md](internal/service/vendor/vendor_quirks.md) |
| Body rewrites before the request goes to an upstream | `service/transform/` | [service/transform](internal/service/transform/README.md) |
| Can this client use this model? | `CanUse` and `Evaluate` in `domain/access.go` | [service/admission](internal/service/admission/README.md) |
| How many tokens did the request cost? | `ParseUsage` in `domain/usage.go` | [service/metering](internal/service/metering/README.md) |
| Is this target broken? | `domain/health.go` | [Passive ejection](internal/service/routing/README.md#passive-ejection) |
| What does Redis contain? | `repository/redis/`: every key name and TTL | [repository/redis](internal/repository/redis/README.md) |
| What Grove pushes and pulls | `service/provisioning/`, `transport/http/admin.go` | [service/provisioning](internal/service/provisioning/README.md) |
| The request pipeline | `GatewayChain` and `IngressChain` in `transport/http/middleware/middleware.go`. The stages are in `builtin.go` and in the files of their names. | [transport/http/middleware](internal/transport/http/middleware/README.md) |
| The reverse proxy | `transport/http/proxy/` | [transport/http/proxy](internal/transport/http/proxy/README.md) |
| Endpoints, headers, signals | `transport/http/server.go`, `lifecycle.go` | [transport/http](internal/transport/http/README.md) |
| The form of a refusal | `transport/respond/` | [Status vocabulary](internal/transport/respond/README.md) |
| Tunables and environment | `config/` | [config](internal/config/README.md) |
| Shutdown, connection drain, binary upgrade | `transport/http/lifecycle.go` | [Signals](internal/transport/http/README.md#signals) |
| How a reload reaches the running state | `built.reload` in `cmd/pathway/main.go` | |

### Vendor types

`service/vendor/` holds one type per upstream. Each type is in the file that has its name: `openai.go`, `deepseek.go`, `baseten.go`, `morph.go`, `anthropic.go`, `engine.go`.

The types are behind the `Vendor` interface in `vendor.go`. The interface has these methods:

- `Headers`
- one method per rewrite
- `CacheKey`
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
proxy ──► engine (or ingress ──► engine)
```

For each stage, and what it reads and writes, see [transport/http/middleware](internal/transport/http/middleware/README.md).

### Layers for one request

This table shows what each layer does for one `POST /openai/v1/chat/completions`:

| Step | Layer | What it does |
|---|---|---|
| 1 | `transport/http` | Does the TLS handshake. `ServeMux` matches the host and the path. |
| 2 | `middleware/auth` | Reads the `Authorization` header. |
| 3 | `service/admission` | `Identify` does one store read. |
| 4 | `repository/redis` | Runs one script: `HGETALL key:…`, then its `team:…`, then each `model_group:…` that the key names. |
| 5 | `domain` | `Evaluate`: pure, no I/O. |
| 6 | `middleware/body` | Does a bounded read, decodes the JSON, and gets the model. |
| 7 | `service/routing` | `Pick`: the sticky read, the in-flight counts, health. |
| 8 | `domain` | `PickRoute`: pure again. It is the full selection rule. |
| 9 | `service/routing` | Claims the slot. |
| 10 | `middleware/transform` | Rewrites the body. Encodes it again if it changed. |
| 11 | `transport/http/proxy` | Forwards the request, streams the response back, and reads the usage frame. |
| 12 | `middleware/meter` (deferred) | Releases the slot. Records the usage and the outcome. |

The table shows two things:

- The decisions (steps 5 and 8) are pure functions over data that a different layer fetched. For this reason, they are the parts with real test coverage.
- Nothing below step 1 knows that it uses HTTP.

## Failure behavior

The general rule: if a dependency fails, continue to serve where possible. A gateway that refuses traffic because it cannot read a counter changes one broken dependency into an outage.

| What fails | Status or log marker | What pathway does |
|---|---|---|
| Redis is unreachable at startup | None | pathway refuses to start. [Details](#store-failures) |
| A `key:` or `model_group:` read fails | 503 | pathway returns 503, never 401. [Details](#store-failures) |
| The in-flight counts are unreadable | None | Each count reads 0, so the selection becomes first-healthy. [Details](#store-failures) |
| The health counters are unreadable | None | Each route stays as Grove pushed it. [Details](#store-failures) |
| A sticky read or write fails | None | The result is one cold prefix cache, not a wrong answer. |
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
| The model has no placement | 503 | pathway returns 503. |
| Grove is down | None | Nothing changes. The gateway serves the last table that Grove pushed, with no time limit. |
| The tunables file is bad | One error line | pathway keeps the running configuration. The error line gives the reason. |
| A new binary does not start | None | The old process continues to serve. The upgrade has no effect. |
| The certificate file is unreadable | None | pathway continues to serve the certificate that is already in memory. |
| pathway uses more memory than the `MemoryMax` of the unit | None | The kernel kills pathway, and systemd starts it again 2 seconds later. [Details](#out-of-memory) |

For the meaning of each status and the form of a refusal, see [Status vocabulary](internal/transport/respond/README.md).

### Store failures

- Redis is unreachable at startup: pathway refuses to start, because a gateway that cannot read its keys serves nothing. If pathway found the failure on the first customer request, the failure would look like a routing fault.
- A `key:` or `model_group:` read fails: the status is 503, never 401. A message that says "we cannot read your key" must not make someone rotate a credential that was correct.
- The in-flight counts are unreadable: each count reads 0, so the selection becomes first-healthy. Balancing is an optimization on a table that is already correct.
- The health counters are unreadable: each route stays as Grove pushed it. Ejection is also an optimization.
- The usage write fails: the request already succeeded, so pathway does not fail it afterward. Its usage goes to the [spool](internal/service/metering/README.md#the-spool) and arrives when the store answers again. `spent` also did not move, so the gate is loose by that request until then.

### Upstream failures

- The engine is dead: pathway returns 502 `upstream unavailable`, and the hop counts against the target. After three such hops in a row, the target leaves rotation.
- The engine accepts the connection but sends no headers: pathway returns 504 `upstream timed out` after `upstream_read_timeout`. A dial that times out is also a 504. The hop counts against the target.
- The upstream goes silent after its headers: pathway cuts the response after `upstream_read_timeout` of silence and records `cut=upstream_idle`. The hop counts against the target. An event stream ends in an `upstream went silent` error event, and pathway drops any other body. pathway never cuts a stream that continues to send data, however long it runs.
- The body of the upstream breaks off: pathway records `cut=upstream`, and the hop counts against the target. An event stream ends in an `upstream broke off the stream` error event, and pathway drops any other body.
- An HTTP/2 upstream connection dies without a close: pathway pings the connection after 15 seconds with nothing received, and closes it 90 seconds later. A request that waits on the connection gets 502 `upstream unavailable` and counts against the target. The next request dials a new connection.

### Client failures

- The client leaves before the upstream answers: pathway cancels the upstream call immediately. The access line shows 499 and `cut=client_left`. The hop does not count against the target.
- The client leaves before a hop, and its cancel fails a store read: the access line shows 499, `failure_class=cancelled`, and `reason=client closed request`. It does not show the 503 that the failed read would give. `error.log` still names the read. A 503 that pathway decided (no placement, none healthy) stays a 503, and so does a store that failed on its own. In neither case does pathway try a fallback for a client that left.
- The client leaves in the middle of a response: pathway cancels the upstream call immediately and records `cut=client_left`. pathway meters what the upstream reported until then, and does not meter the remainder.
- The client stops reading a response: when the client takes nothing for `upstream_read_timeout`, pathway cancels the upstream call and records `cut=client_left`. The hop does not count against the target. If the client comes back to an event stream, the stream ends in a `client stopped reading the stream` error event. The request ends when the connection of the client ends.
- The client sends its body too slowly: pathway returns 408 when 60 seconds pass without the part that `body` reads. pathway routes nothing and bills nothing.

### Full replicas

If every replica is full, pathway waits up to `capacity_wait` and then returns 429. The status is different from 503 on purpose, because the model is up. During the wait, pathway claims nothing and bills nothing.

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

Seed the state as Grove does. Then send a request:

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

If nothing listens on `:8000`, the last call is a 502 and nothing accrues. This is the correct behavior, and it is useful to see it one time. A request that nobody served is not a request of the client, and the failure counts against the target.

For token counts, point `engine_url` at a real vLLM, or at the fake vLLM in `dataplane_test.go`.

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

Grove deploys pathway from its `install_gateway_agent` role:

1. Grove downloads the checksummed asset.
2. Grove installs the asset to `/usr/local/bin/pathway`.
3. Grove runs pathway under systemd as an unprivileged user, with `PIDFile=` inside a `RuntimeDirectory=`.

The PID changes on an upgrade. systemd follows the child process through the file that tableflip writes in that directory. The other method is `Type=notify` with `NotifyAccess=all`.

Each type of change has its own action:

| Change | Action | Effect |
|---|---|---|
| New binary | Copy the binary, then `systemctl reload` (SIGHUP). | No connection drops. |
| Changed tunable | Write `config.json`, then send SIGUSR1. | No restart. |
| Changed `agent.env` | Restart. The child process reads the environment from systemd, so a reload does not read the change. | This is the only case with a connection drain, and it is rare. |
| Renewed certificate | Copy the file. | Nothing else is necessary, because the loader watches the mtime of the file. |

To deploy a release from Grove:

1. In Grove Settings, set **Pathway Repo**.
2. Create a Pathway Update. Set **Release** to the release tag, for example `v0.0.5`.
3. Select **Gateways**, **Ingresses**, or both.
4. Click **Start**.

The Pathway Update deploys each server in turn and stops at the first failure.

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

The document continues to report the pinned release. A box on a dev build shows that release until the next **Deploy Agent** click installs the pinned release again. This is intended: a dev deploy is a temporary state, and **Deploy Agent** ends it.

### Memory limits

The memory limits are in the systemd unit, not in this code. Grove writes a drop-in with `MemoryMax`, and with `GOMEMLIMIT` at 90% of `MemoryMax`. Thus the garbage collector works harder before the kernel kills a process.

A change of `MemoryMax` applies to the running process. `GOMEMLIMIT` is an environment value, and a child process that SIGHUP starts copies the environment of its parent. Thus pathway reads a changed `GOMEMLIMIT` only at a full restart.

During a handover, the parent process in connection drain shares the cgroup with the child process. Each process has its own 90% limit.

## Validation

```sh
go build ./... && go vet ./... && go test ./...
go test -race ./internal/transport/http
```

The tests need no running service:

- `repository/memory` is an in-memory store that behaves as a real store does.
- `internal/transport/http/dataplane_test.go` runs the full chain against a fake vLLM through `httptest`.

Read `dataplane_test.go` first, because it shows the request as the engine receives it.

`cmd/pathway/architecture_test.go` enforces the layer rules. See [Invariants](#invariants).
