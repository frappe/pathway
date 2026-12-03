# transport/http: endpoints, headers and signals

## Purpose

`transport/http` is the HTTP layer of pathway. It serves the public endpoints, sets and removes headers, and handles the signals for binary upgrade, reload and shutdown. It does not make the decisions for a request. The stages in [middleware](middleware/README.md) make them, and [proxy](proxy/README.md) forwards the request.

In this file, a surface is the base path that a client uses (`/openai` or `/anthropic`). The hop is the request that pathway sends to the upstream.

Main sections:

- [Public endpoints](#public-endpoints): each endpoint, its caller and its answer.
- [Headers](#headers): the headers that pathway sets, reads and relays.
- [Signals](#signals): binary upgrade, reload and shutdown.

## Public endpoints

These are the endpoints of a gateway. The routes are in `DataHandler` in `server.go`.

| Method | Path | Caller | Answer |
|---|---|---|---|
| Any | `/openai/*` | OpenAI clients | The data path. See [OpenAI data path](#openai-data-path). |
| Any | `/anthropic/*` | Anthropic clients | The data path, for `/v1/messages` only. See [Anthropic data path](#anthropic-data-path). |
| Any | `/v1/*` | No valid caller | A 404 that names the correct base. See [Paths at the root](#paths-at-the-root). |
| `GET` | `/openai/v1/models` | OpenAI clients | The models that the key can use through the OpenAI surface. See [Model lists](#model-lists). |
| `GET` | `/anthropic/v1/models` | Anthropic clients | The same list in the list shape of Anthropic, for the Anthropic surface. See [Model lists](#model-lists). |
| Any other method | The two model list paths | Any client | 405 with `Allow: GET`. See [Model lists](#model-lists). |
| `GET` | `/v1/key/balance` | Any client with a key | `{"balance", "spent"}` for the calling key. See [Key balance](#key-balance). |
| `GET` | `/` | Any client | A banner: `status`, `message` and `usage`. No key is necessary. |
| Any | `/healthz` | Health checks and monitors | 200, or 503. See [Health check](#health-check). |

These rules apply to the table:

- The data path takes any method. A chat request is a `POST`. A realtime upgrade is a `GET`.
- The model lists, the key balance and the banner pass the `drain` stage. Thus they answer 503 during a connection drain and in maintenance.
- An ingress has none of these routes except `/healthz`. Every other path on an ingress goes to the [ingress chain](middleware/README.md#ingress-chain).
- The admin endpoints under `/grove-admin/` are in [provisioning](../../service/provisioning/README.md). For the host names on which each group answers, see [Host names](../../config/README.md#host-names).
- Each request leaves an access line, a 404 and a health check included.

### OpenAI data path

`/openai/*` is the data path for OpenAI clients. Set `OPENAI_BASE_URL=<gateway>/openai/v1`. The base URL of the OpenAI SDK carries the `/v1`. The base URL of the Anthropic SDK does not.

pathway removes the `/openai` base and sends the request through the [chain](middleware/README.md). The upstream gets the rest of the path, for example `/v1/chat/completions`.

- pathway does not limit the paths under this base, with one exception: `/v1/messages` is a 404 that points to `/anthropic`. pathway identifies the caller first, so a request without a valid key gets a 401.
- A model on an engine or an ingress can serve any path that the engine answers: chat, completions, embeddings, audio, and the realtime upgrade.
- A model on a vendor serves only `/v1/chat/completions` and `/v1/embeddings` on this surface. For any other path, `route` returns 404 `<model> does not serve <path>`.

### Anthropic data path

`/anthropic/*` is the data path for Anthropic clients. Set `ANTHROPIC_BASE_URL=<gateway>/anthropic`.

- This path serves `/v1/messages` only. Any other path under it is a 404 in the shape of Anthropic. pathway identifies the caller first, so a request without a valid key gets a 401.
- The client sends its key in `x-api-key` or as a Bearer. This is true on both surfaces. If the request has an `Authorization` header, pathway reads that header and not `x-api-key`.

The message of the 404 is the same on both surfaces, with the base that the client used:

```
no such path under /anthropic; Anthropic clients use /anthropic/v1/messages
```

### Paths at the root

`/v1/*` serves nothing, with any method. The one exception is `GET /v1/key/balance`. pathway returns a 404 that names the base for the path. It does not ask for a key. `/v1/messages` gets the Anthropic base, and every other path gets the OpenAI base:

```
no such path at root; OpenAI clients use /openai/v1/chat/completions
no such path at root; Anthropic clients use /anthropic/v1/messages
```

The body of this 404 has the OpenAI error shape for both paths.

### Model lists

pathway answers `GET /openai/v1/models` and `GET /anthropic/v1/models` itself. It never forwards them, because an engine knows only its own model.

- With a key, `GET /openai/v1/models` lists the models that the key can use through the OpenAI surface.
- With a key, `GET /anthropic/v1/models` lists the models that the key can use through the Anthropic surface, in the list shape of Anthropic.
- Any other method on one of the two paths gets a 405 with `Allow: GET`. pathway does not forward it.

A model is in the list of a surface if both of these are true:

- The key can use the model: a group of the key or its allow list grants it, and its deny list does not name it.
- The model has at least one route that has pricing and speaks the dialect of the surface. pathway does not look at the health of the route.

The refusals are:

| Status | Message | Cause |
|---|---|---|
| 401 | `missing api key`, `unknown api key` | No key, or a key that the store does not have. |
| 401 | `unknown or revoked api key` | The status of the key is not `active`. |
| 403 | `this key is restricted to geography <g>` | The key is pinned to a different geography. |
| 503 | `key store error`, `group store error`, `route store error` | The store is unreadable. |

A key that is past its cap still gets the list. The same checks and refusals apply to [Key balance](#key-balance), without the route read.

The OpenAI list has this shape. `created` is the time of the request. `owned_by` is the part of the id before the first `/`, or `frappe` for an id with no `/`.

```json
{"object": "list", "data": [{"id": "qwen3-4b", "object": "model", "created": 1796256000, "owned_by": "frappe"}]}
```

The Anthropic list has this shape. `display_name` is the id, and `created_at` is the time of the request.

```json
{"data": [{"type": "model", "id": "qwen3-4b", "display_name": "qwen3-4b", "created_at": "2026-12-03T00:00:00Z"}], "has_more": false, "first_id": "qwen3-4b", "last_id": "qwen3-4b"}
```

The 405 has a reason. Without it, a chat body that a client sends with POST to the list goes to the data path. pathway then refuses it as a model that "does not serve" the path.

Only the exact path is a model list. A path below it, such as `/openai/v1/models/<id>`, goes to the data path.

### Key balance

pathway answers `GET /v1/key/balance` itself. The body has two numbers, in US dollars to the cent:

```json
{"balance": 9.75, "spent": 0.25}
```

It shows what the calling key has left of its own cap on this store over its window. The window is this month (UTC), or the life of the key.

- `balance` is `budget − spent`, with a minimum of 0.00. It is the amount that the key can still spend.
- A key that is one streamed answer past its cap reads 0.00, and `spent` shows by how much.
- A key that is past its cap can still read the balance, because that is when a holder asks for it.
- The answer shows nothing of the balance of the team, so every key can read it. It also does not show the `limited` flag of the team. A key of a suspended team can read a balance above 0 and still get a 402 on a request.

### Health check

`/healthz` returns 200 with the body `ok`. It needs no key, and it answers on every host name and on each listener. It returns 503 in these conditions, which it tests in this order:

| Condition | Message of the 503 |
|---|---|
| pathway is in a connection drain. | `draining` |
| pathway is in maintenance. | `maintenance` |
| The store of the box does not answer a `PING`. | `store unreachable` |

The 503 has the OpenAI error shape. The message is a fixed word, because the endpoint is open to the internet.

`/healthz` does not look at the routes. A box with no healthy route still returns 200.

The answer has one header, `X-Grove-Contact-Age`. Its value is the seconds since the last admin call that had the correct token. The header is absent until the first such call after the process starts. The value is a number for a monitor. It is never a reason to return 503.

## Headers

The table lists the headers that a client sees on a response, and every `X-Grove-*` header.

| Header | Direction | Meaning |
|---|---|---|
| `X-Grove-Session` | client → gateway | Names the session of the caller (see [Session affinity](../../service/routing/README.md#session-affinity)). pathway removes it before the hop. |
| `X-Grove-Metadata` | client → gateway | The tags of the caller for the access line (see [Correlation](middleware/README.md#correlation)). pathway removes it before the hop. |
| `X-Request-Id` | gateway → client, gateway → engine or ingress | pathway sets this request id on every response, and on the hop to an engine or an ingress. It does not send the id to a vendor. It does not set `Request-Id`. |
| `X-Grove-Fallback` | gateway → client | Present only when a fallback model took the request. The value is the name of that model. |
| `X-Grove-Changed` | gateway → client | Present only when a rewrite reports a change that alters what the model does. See [`X-Grove-Changed` values](#x-grove-changed-values). |
| `Retry-After` | gateway → client, or upstream → client | When to come back. pathway sets it on a 429 from a rate limit and on the 503 of `drain`. Otherwise it relays the header of the upstream. |
| `X-Should-Retry` | gateway → client | `false` on a 429 from a rate limit whose `Retry-After` is more than 60 seconds. See [respond](../respond/README.md). |
| `Content-Type`, `Content-Length`, `Content-Encoding`, `Content-Disposition`, `Cache-Control` | upstream → client | pathway relays them. It removes `Content-Length` when it changes the body. See [proxy](proxy/README.md). |
| `Upgrade`, `Connection`, `Sec-WebSocket-Accept`, `Sec-WebSocket-Protocol`, `Sec-WebSocket-Extensions` | upstream → client | pathway relays them. They are the handshake of an upgrade. |
| `X-Grove-Model`, `X-Grove-Session-Key` | gateway → ingress | The model to pick a replica of, and the SHA-256 of the session to keep on that replica. pathway removes them from a request of a client. |
| `X-Grove-Engine` | ingress → gateway | The deployment of the replica that served. The gateway writes it to the access line as `engine`, and does not relay it to the client. |
| `X-Grove-Reason` | ingress → gateway | Why the ingress refused. The gateway reads it and does not relay it. With `no-replica`, that 503 does not count against the ingress. |
| `X-Grove-Admin-Token` | Grove → gateway or ingress | Gates every admin endpoint. A wrong or absent token gets a plain 403 `forbidden`. |
| `X-Grove-Contact-Age` | gateway → caller of `/healthz` | The seconds since the last admin call with the correct token. See [Health check](#health-check). |

### Request headers on the hop

`route`, `upstreamauth` and `proxy` change these headers of the request before it goes to the upstream. pathway forwards every other request header of the client as the client sent it.

| Header | What pathway does |
|---|---|
| `Authorization`, `x-api-key` | Removes the credential of the client. Then sets the credential of the upstream. |
| `X-Grove-Metadata`, `X-Grove-Session`, `X-Grove-Model`, `X-Grove-Session-Key` | Removes them. Sets the last two again on a hop to an ingress. |
| `X-Forwarded-For`, `X-Real-IP` | Sets both to the address of the peer. A value that the client sent is lost. |
| `X-Forwarded-Proto` | Forwards the value that the client sent. pathway does not set it. |
| `X-Request-Id` | Sets it to the request id. Removes it on a hop to a vendor. |
| `Accept-Encoding` | Removes it, so that the upstream does not compress the body that pathway reads for usage. |
| `Host` | Sets it to the host of the upstream. |
| Extra headers of a vendor route | Sets each header of the `headers` field of the route, then the auth headers of the vendor type. |

For the details, see [`upstreamauth`](middleware/README.md#upstreamauth).

### `X-Grove-Changed` values

The value lists what pathway changed in the request that alters what the model does. Each item is `field=value`. A comma and a space separate the items. A rename of a field is not an item. The possible items are:

| Item | When |
|---|---|
| `service_tier=default` | The body had `service_tier`. pathway removes it for every upstream. |
| `speed=default` | A `/v1/messages` body for a vendor had `speed`. pathway removes it. |
| `reasoning_effort=none` | An OpenAI route: the body has tools and no `reasoning_effort`. |
| `temperature=default`, `top_p=default`, `logprobs=default`, `top_logprobs=default` | An OpenAI route: pathway removes the sampling field while the model reasons. |
| `thinking=disabled` | A DeepSeek route: pathway turns off thinking for a forced tool call. |
| `<field>=none` | The vendor type drops the field. Morph drops `run_id`, `parent_run_id`, `run_final`, `program_id`, `parent_program_id` and `program_final`. |

`transform` sets the header again for each attempt. Thus the header describes the attempt whose answer the client got. See [vendor](../../service/vendor/README.md) and [vendor_quirks.md](../../service/vendor/vendor_quirks.md).

### Upstream headers that reach the client

pathway relays only these 11 upstream headers. Nothing else that an upstream sends reaches the client. The list is `relayed` in `internal/transport/http/proxy/proxy.go`. To relay one more header, add it to that list.

- `Content-Type`, `Content-Length`, `Content-Encoding`, `Content-Disposition`, `Cache-Control`
- `Retry-After`
- `Upgrade`, `Connection`
- `Sec-WebSocket-Accept`, `Sec-WebSocket-Protocol`, `Sec-WebSocket-Extensions`

Thus pathway stops these headers of an upstream, among others:

- Its own request ids. The `X-Request-Id` that the client sees is always the id of pathway.
- Its cookies
- `alt-svc`, `via` and `strict-transport-security`
- The rate limits of the account that pathway calls the vendor with (`x-ratelimit-*`). These limits are not the limits of the caller.
- The `X-Grove-*` headers of an ingress

pathway reads some of the stopped headers before it removes them, and writes them to the access line. See [Vendor headers on the access line](middleware/README.md#vendor-headers-on-the-access-line).

### The model that served

No header names the model that served. The `model` field of the body names it on every response. If that model is not the model that the client asked for, `X-Grove-Fallback` names it too.

## Signals

| Signal | Effect |
|---|---|
| `SIGHUP` | Binary upgrade. pathway starts a child process from the binary at its own path and gives it the listening sockets. See [Binary upgrade](#binary-upgrade). |
| `SIGUSR1` | Reload. pathway reads the tunables file again. See [Tunables](../../config/README.md#tunables). |
| `SIGTERM`, `SIGINT` | Connection drain. pathway stops serving, finishes the requests in flight, and exits. See [Shutdown](#shutdown). |

The code is `Lifecycle` in `lifecycle.go`. It uses the `tableflip` library for the upgrade.

### Binary upgrade

1. Replace the binary on disk by rename (see [Rules for the binary](#rules-for-the-binary)).
2. Send `SIGHUP` to pathway.
3. pathway starts a child process from `os.Args[0]`, which is now the new binary. The child gets the environment of the parent.
4. The child inherits the listening file descriptors, starts to serve on them, and signals that it is ready. If `GROVE_PID_FILE` is set, the child writes its PID to that file.
5. The parent does a connection drain behind the child, with no `lame_duck` window. Then the parent exits.

pathway refuses no connection during the upgrade, and no connection waits in a queue without an answer. This is important because a streaming completion runs for minutes. A stop and a start would make clients wait for that time.

These rules apply:

- A bad binary has no effect. The child can fail to start, or not signal that it is ready within `upgrade_timeout` (default 30 seconds). In those cases, the parent writes an error line that starts with `upgrade failed` to the process log, and continues to serve.
- The child reads the tunables file when it starts. It does not read the environment file: a change of the environment needs a restart of the service.
- In step 5, the parent sets the drain flag. A request that arrives at the parent after that, on a connection that was already open, gets the 503 of [`drain`](middleware/README.md#drain) with `Connection: close`.
- The running requests of the parent get `drain_timeout` to finish, as in a [shutdown](#shutdown).

#### Rules for the binary

- Replace the binary by rename, never by truncation. An overwrite of a running executable fails with `text file busy`. `ansible.builtin.copy` already writes a new file and then renames it.
- Start pathway by absolute path. pathway starts the child from `os.Args[0]`, and a relative path resolves against the working directory. The process logs one warning at startup if it sees a relative path.

### Shutdown

1. pathway receives `SIGTERM` or `SIGINT`.
2. pathway sets the drain flag first.
3. For `lame_duck` (default 5 seconds), pathway continues to accept connections. The data path and `/healthz` answer 503. `/grove-admin` continues to answer.
4. pathway closes the listeners (`Server.Shutdown`).
5. The requests that run get `drain_timeout` (default 630 seconds) to finish. The time starts after the `lame_duck` window.
6. pathway closes every connection that is still open after `drain_timeout` (`Server.Close`).
7. pathway exits.

Notes on the steps:

- The `lame_duck` window lets a health check see the 503. `Server.Shutdown` closes the listener immediately. Without the window, a new connection is refused and gets no answer, and only a keep-alive connection that is already open sees the 503.
- pathway reads `lame_duck` and `drain_timeout` from the tunables when the shutdown starts. Thus a reload before the signal changes them for that shutdown.
- The default `drain_timeout` is longer than the default `upstream_read_timeout` (600 seconds). Thus the shutdown does not cut a request that waits for a silent upstream. It cuts a request that still runs after `drain_timeout`, for example a stream that sends data for longer than that.
- In step 6, pathway does not wait for the handlers of the connections that it closes. The process can exit before a handler releases its in-flight slot and records its usage. The store drops such a slot after 15 minutes.
- An upgrade handover has no `lame_duck` window, because the child already accepts connections on the same socket.
- The systemd unit of Grove gives the stop 700 seconds (`TimeoutStopSec=700`). A `lame_duck` plus a `drain_timeout` above that value lets systemd kill the process first.

### Value of `lame_duck`

- Set `lame_duck` to at least one health-check interval of the system in front of pathway. With a shorter value, the balancer can still send requests when the socket closes. Those clients get connection refused, and not a 503 that they can retry.
- `0s` skips the window and closes the socket immediately.
- The window never refuses requests that already run. It refuses only new requests.
