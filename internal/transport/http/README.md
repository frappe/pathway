# transport/http: endpoints, headers and signals

## Purpose

`transport/http` is the HTTP layer of pathway. It serves the public endpoints, sets and removes headers, and handles the signals for binary upgrade, reload and shutdown. It does not make the decisions for a request. The stages in [middleware](middleware/README.md) make them, and [proxy](proxy/README.md) forwards the request.

In this file, a surface is the base path that a client uses (`/openai` or `/anthropic`). The hop is the request that pathway sends to the upstream.

Main sections:

- [Public endpoints](#public-endpoints): each endpoint, its caller and its answer.
- [Headers](#headers): the headers that pathway sets, reads and relays.
- [Signals](#signals): binary upgrade, reload and shutdown.

## Public endpoints

| Method | Path | Caller | Answer |
|---|---|---|---|
| `POST` | `/openai/v1/*` | OpenAI clients | The data path. See [OpenAI data path](#openai-data-path). |
| `POST` | `/anthropic/v1/*` | Anthropic clients | The data path, for `/v1/messages` only. See [Anthropic data path](#anthropic-data-path). |
| `POST` | `/v1/*` | No valid caller | A 404 that names the correct base. See [Paths at the root](#paths-at-the-root). |
| `GET` | `/openai/v1/models` | OpenAI clients | The models that the key can use through the OpenAI surface. See [Model lists](#model-lists). |
| `GET` | `/anthropic/v1/models` | Anthropic clients | The same list in the list shape of Anthropic, for the Anthropic surface. See [Model lists](#model-lists). |
| Any other method | The two model list paths | Any client | 405 with `Allow: GET`. See [Model lists](#model-lists). |
| `GET` | `/v1/key/balance` | Any client with a key | `{"balance", "spent"}` for the calling key. See [Key balance](#key-balance). |
| `GET` | `/healthz` | Health checks and monitors | 200, or 503. See [Health check](#health-check). |

### OpenAI data path

`POST /openai/v1/*` is the data path for OpenAI clients. Set `OPENAI_BASE_URL=<gateway>/openai/v1`. The base URL of the OpenAI SDK carries the `/v1`. The base URL of the Anthropic SDK does not.

This path serves everything that an engine answers in the OpenAI shape: chat, completions, embeddings, audio, and the realtime upgrade. `/v1/messages` under this path is a 404 that points to `/anthropic`.

### Anthropic data path

`POST /anthropic/v1/*` is the data path for Anthropic clients. Set `ANTHROPIC_BASE_URL=<gateway>/anthropic`.

- This path serves `/v1/messages` only. Any other path under it is a 404 in the shape of Anthropic. pathway identifies the caller first, so a request without a valid key gets a 401.
- The client sends its key in `x-api-key` or as a Bearer.

### Paths at the root

`POST /v1/*` serves nothing. It returns a 404 that names the base for the path, for example `/openai/v1/chat/completions` or `/anthropic/v1/messages`.

### Model lists

pathway answers `GET /openai/v1/models` and `GET /anthropic/v1/models` itself. It never forwards them, because an engine knows only its own model.

- With a key, `GET /openai/v1/models` lists the models that the key can use through the OpenAI surface.
- With a key, `GET /anthropic/v1/models` lists the models that the key can use through the Anthropic surface, in the list shape of Anthropic.
- Without a key, the answer is 401.
- Any other method on one of the two paths gets a 405 with `Allow: GET`. pathway does not forward it.

The 405 has a reason. Without it, a chat body that a client sends with POST to the list goes to the data path. pathway then refuses it as a model that "does not serve" the path.

### Key balance

pathway answers `GET /v1/key/balance` itself. The body is `{"balance", "spent"}`, in US dollars to the cent. It shows what the calling key has left of its own cap on this store over its window. The window is this month, or the life of the key.

- `balance` is `budget − spent`, with a minimum of 0.00. It is the amount that the key can still spend.
- A key that is one streamed answer past its cap reads 0.00, and `spent` shows by how much.
- A key that is past its cap can still read the balance, because that is when a holder asks for it.
- The answer shows nothing of the balance of the team, so every key can read it.

### Health check

`GET /healthz` returns 200. It returns 503 in these conditions:

- pathway is in a connection drain.
- pathway is in maintenance.
- The store of the box does not answer a `PING`.

The body is a fixed word. The answer has one header, `X-Grove-Contact-Age`. Its value is the seconds since Grove last called an admin endpoint. The header is absent until Grove calls an admin endpoint after the process starts. The value is a number for a monitor. It is never a reason to return 503.

## Headers

The table lists the headers that a client sees on a response, and every `X-Grove-*` header.

| Header | Direction | Meaning |
|---|---|---|
| `X-Grove-Session` | client → gateway | Names the session of the caller (see [Session affinity](../../service/routing/README.md#session-affinity)). pathway removes it before the hop. |
| `X-Grove-Metadata` | client → gateway | The tags of the caller for the access line (see [Correlation](middleware/README.md#correlation)). pathway removes it before the hop. |
| `X-Request-Id` | gateway → client, gateway → upstream | pathway sets this request id on every response and on the hop, under the one name. The Anthropic SDK reads `Request-Id`, which pathway does not set. |
| `X-Grove-Fallback` | gateway → client | Present only when a fallback model served. The value is the key of that model. |
| `X-Grove-Changed` | gateway → client | Present only when pathway changed what the model does for the vendor that answered. See [`X-Grove-Changed` values](#x-grove-changed-values). |
| `Retry-After` | gateway → client, or upstream → client | Present when pathway or the upstream says when to come back. pathway sets it on its own 429 and 503, and otherwise relays the header of the upstream. |
| `Content-Type`, `Content-Length`, `Content-Encoding`, `Content-Disposition`, `Cache-Control` | upstream → client | pathway relays them as the upstream sent them. |
| `Upgrade`, `Connection`, `Sec-WebSocket-*` | upstream → client | pathway relays them. They are the handshake of an upgrade. |
| `X-Grove-Model`, `X-Grove-Session-Key` | gateway → ingress | The model to pick a replica of, and the session to keep on that replica. pathway removes them from a request to an upstream that is not an ingress. |
| `X-Grove-Engine` | ingress → gateway | The replica that served, so that usage reaches a placement that the gateway did not pick. The gateway reads it and does not relay it to the client. |
| `X-Grove-Reason` | ingress → gateway | Why the ingress refused. The gateway reads it and does not relay it. With `no-replica`, that 503 does not count against the ingress. |
| `X-Grove-Admin-Token` | Grove → gateway or ingress | Gates every admin endpoint. |
| `X-Grove-Contact-Age` | gateway → caller of `/healthz` | The seconds since Grove last called an admin endpoint. See [Health check](#health-check). |

### `X-Grove-Changed` values

The value lists what pathway changed in the request that alters what the model does. Each item is `field=value`, and commas separate the items. The possible items are:

- `reasoning_effort=none`
- `thinking=disabled`
- A dropped field, as `temperature=default` or `service_tier=default`

See [vendor_quirks.md](../../service/vendor/vendor_quirks.md).

### Upstream headers that reach the client

pathway relays only the upstream headers in the table above. Nothing else that an upstream sends reaches the client. The list is `relayed` in `internal/transport/http/proxy/proxy.go`. To relay one more header, add it to that list.

pathway stops these headers of a vendor:

- Its ids and timestamps
- Its cookies
- `alt-svc`, `via` and `strict-transport-security`
- Its own request ids
- The rate limits of the account that we call the vendor with (`x-ratelimit-*`). These limits are ours and not the caller's.

Evidence from 2026-10-05: without the list, a Baseten response carried twelve `x-baseten-*` headers and four `x-ratelimit-*` headers to the client.

### The model that served

No header names the model that served. The `model` field of the body names it on every response. If that model is not the model that the client asked for, `X-Grove-Fallback` names it too.

## Signals

| Signal | Effect |
|---|---|
| `SIGHUP` | Binary upgrade. pathway forks a child on the current binary and gives it the listening sockets. See [Binary upgrade](#binary-upgrade). |
| `SIGUSR1` | Reload. pathway reads `config.json` again. |
| `SIGTERM`, `SIGINT` | Connection drain. pathway stops serving, finishes the requests in flight, and exits. See [Shutdown](#shutdown). |

### Binary upgrade

1. Replace the binary on disk by rename (see [Rules for the binary](#rules-for-the-binary)).
2. Send `SIGHUP` to pathway.
3. pathway forks a child on the current binary.
4. The child inherits the listening file descriptors and starts to accept connections immediately.
5. The parent does a connection drain behind the child, with no `lame_duck` window.

pathway refuses no connection during the upgrade, and no connection waits in a queue without an answer. This is important because a streaming completion runs for minutes. A stop and a start would make clients wait for that time.

A bad binary has no effect. The child can fail to start, or never signal that it is ready. In those cases, the parent logs the failure and continues to serve on the old binary.

#### Rules for the binary

- Replace the binary by rename, never by truncation. An overwrite of a running executable fails with `text file busy`. `ansible.builtin.copy` already writes a new file and then renames it.
- Start pathway by absolute path. pathway starts the child from `os.Args[0]`, and a relative path resolves against the working directory. The process logs one warning at startup if it sees a relative path.

### Shutdown

1. pathway receives `SIGTERM` or `SIGINT`.
2. pathway sets the drain flag first.
3. For `lame_duck` (default 5s), pathway continues to accept connections and answers 503.
4. pathway closes the listener (`Server.Shutdown`).
5. The live handlers get `drain_timeout` (default 630s) to finish.
6. pathway closes every handler that still runs after `drain_timeout`.
7. pathway exits.

Notes on the steps:

- The `lame_duck` window lets a health check see the 503. `Server.Shutdown` closes the listener immediately. Without the window, a new connection is refused and gets no answer, and only a keep-alive connection that is already open sees the 503.
- `drain_timeout` is longer than the upstream read timeout. Thus the shutdown never cuts a stream that the engine can finish.
- A closed handler still runs its defers. Thus pathway releases every in-flight slot and records all usage that it captured.
- An upgrade handover has no `lame_duck` window, because the child already accepts connections on the same socket.

### Value of `lame_duck`

- Set `lame_duck` to at least one health-check interval of the system in front of pathway. With a shorter value, the balancer can still send requests when the socket closes. Those clients get connection refused, and not a 503 that they can retry.
- `0` skips the window and closes the socket immediately.
- The window never refuses requests that already run. It refuses only new requests.
