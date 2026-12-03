# transport/http/proxy: the reverse proxy

## Purpose

The `proxy` package forwards an admitted request to its upstream and streams the response to the client. It keeps the upstream connections, measures each hop, and applies the read timeout. It does not select the upstream. The [middleware](../middleware/README.md) stages do that before `Forward` runs.

In this file, a hop is one exchange between pathway and an upstream for a request. A surface is the base path that a client uses: `/openai` or `/anthropic`.

Main sections:

- [The hop](#the-hop): what `Forward` sends and what it records.
- [Upstream connections](#upstream-connections): the pool, its cost and the HTTP/2 ping.
- [Hop timing](#hop-timing): the events of a hop on the access line.
- [Streaming](#streaming): the read timeout, the model id and the error event.
- [Failure behavior](#failure-behavior): what the client gets when the hop fails.
- [Constraints](#constraints).

## The hop

`Forward` in `proxy.go` does one hop with `httputil.ReverseProxy`. The caller gives it the URL of the upstream, the vendor type, and an `Outcome` to fill.

`Forward` builds the request to the upstream as follows:

- The URL is the URL of the upstream with the path of the client appended. For example, the upstream `https://box/e/md-00007` and the path `/v1/chat/completions` give `https://box/e/md-00007/v1/chat/completions`. The query string stays.
- `Host` is the host of the upstream.
- It removes `Accept-Encoding`, so that the upstream does not compress the body that the usage tee reads.
- It keeps the `X-Forwarded-For` and `X-Real-IP` that `upstreamauth` set, and an `X-Forwarded-Proto` that the client sent.
- Every other header goes on as the chain left it. See [Request headers on the hop](../README.md#request-headers-on-the-hop).

`Forward` records these values in the `Outcome`. `meter` and the access line read them:

| Field | Value |
|---|---|
| `Status` | The status of the upstream. 0 if the hop gave none. |
| `Usage`, `UsageStart`, `ServedModel` | What the usage tee read from the body: the last usage line, the first one, and the model id on them. |
| `Answer` | What the vendor type read from the response headers: the request id of the vendor, its timing, its retries, and on a refusal its `Retry-After` and headroom. |
| `Deployment`, `Reason` | The `X-Grove-Engine` and `X-Grove-Reason` headers of an ingress. `Reason` is also the message that pathway gave the client when the hop had no status. |
| `Cut` | Who ended a response that did not finish. See [Read timeout](#read-timeout). |
| `Class` | The failure class, from the status alone or from `Cut`. See [Failure classes](../middleware/README.md#failure-classes). |
| `Hop` | The times of the events of the hop. See [Hop timing](#hop-timing). |

On a response, `Forward` keeps only the headers in the list `relayed`. See [Upstream headers that reach the client](../README.md#upstream-headers-that-reach-the-client).

A `101` response is an upgrade. `Forward` puts no wrapper on its body, so pathway reads no usage from a realtime session.

## Upstream connections

pathway keeps upstream connections open and uses them again. `proxy.Proxy` holds one `http.Transport` for each combination of scheme, host and verification setting of a target. Each `http.Transport` uses the keep-alive of Go:

- It holds a maximum of 64 idle connections per host.
- It closes a connection that is unused for `upstream_keepalive_timeout` (default 300 seconds).

The other settings of the transport are fixed:

- The dial timeout is 10 seconds, and the TLS handshake timeout is 10 seconds.
- The TCP keep-alive is 30 seconds.
- The minimum TLS version is 1.2.
- The wait for the response headers is `upstream_read_timeout`.
- The transport asks for no compression.

`ForceAttemptHTTP2` is on. A target that offers h2 carries its concurrent requests as streams on one connection. The requests share the connection whichever credential of the vendor each request uses, because the credential is a header and not a connection. An HTTP/1.1 target uses one connection for each request in flight, from the same pool.

### Cost of a new connection

A request pays for a dial and a TLS handshake when the pool has no free connection to the host. The pool of a host is empty after one of these events:

- A start or a binary upgrade.
- `upstream_keepalive_timeout` passes with no traffic to that host.
- A SIGUSR1 changes any tunable, because `Reconfigure` drops the whole pool. Requests in progress finish on their connection.

Each new connection does a full handshake, because no TLS session cache is set. The pool size is not a tunable. It is set in `proxy.transportFor`.

### HTTP/2 ping

pathway pings an HTTP/2 connection that delivers nothing for 15 seconds. If no answer comes within a further 90 seconds, pathway closes the connection. The two values are `PingAfter` and `PingTimeout` in `proxy.Options`. They are not tunables.

The ping finds a connection that died without a FIN or an RST. Such a connection continues to take new requests while traffic keeps it busy. The idle close does not reach it, because that close runs only on a connection with no request on it. Without the ping, each request on that connection hangs until `upstream_read_timeout`.

pathway sets the ping through `Transport.HTTP2` (`SendPingTimeout` and `PingTimeout`). For this reason, `go.mod` asks for Go 1.24.

## Hop timing

pathway records the events of each hop into `Outcome.Hop` (`hop.go`). Most events come from `net/http/httptrace`:

- Connect start and connect done
- TLS handshake start and done
- Connection obtained, with a flag that says if it came from the pool
- Request written
- First byte of the response headers
- First byte of the body, from the first read of the body
- Hop done, when `Forward` returns

The events go to the access line as the group `hop`. The group `latency` on that line has the time of the hop as `upstream_ms`. See [Timing groups](../middleware/README.md#timing-groups).

pathway also counts the reads of the body as they pass. `idleBody` tells the hop about each read that brought bytes, and the hop keeps the longest silence between two such reads. The results are `hop.chunks` and `hop.gap_max`. A stream that stalled for less than the read timeout shows in `hop.gap_max`.

### Stream timeline

The stream timeline shows where in the stream a stall occurred.

- If the `stream_timeline` tunable is on, the hop also keeps the arrival time of each read. pathway then writes one `stream timeline` line to the process log, at level `info`. The line has the fields `rid`, `target`, `cut` and `reads_ms`. `reads_ms` holds offsets from the first body byte, in milliseconds. `rid` is blank for a hop to a vendor.
- If the tunable is off, pathway keeps nothing.

The access line never carries the timeline, so that the one line per request stays a record of fixed size.

### Trace callbacks

The trace is on the context of the hop. ReverseProxy clones that context into the outbound request and composes the trace with its own. Two callbacks can run after `Forward` returns:

- A dial continues after its request is cancelled.
- A body is still being written when the server answers early.

For this reason, `Hop` has a lock and `Outcome` holds it by pointer.

## Streaming

pathway does not buffer the response. `FlushInterval: -1` sends each write to the client immediately. The usage tee (`proxy/usagetee.go`) reads the bytes that pathway already copies, and writes nothing back.

`Forward` puts these wrappers on the body of the response, from the inside to the outside:

| Wrapper | File | What it does | Changes the bytes |
|---|---|---|---|
| Idle body | `idlebody.go` | Applies the read timeout and counts the reads. | No |
| Usage tee | `usagetee.go` | Keeps the usage lines. See [Usage source](../../../service/metering/README.md#usage-source). | No |
| Relay of the vendor type | `service/vendor` | A place for a vendor type to change the body. No vendor type changes it. | No |
| Model swap | `modelswap.go` | Puts the model id of the client in place of the id of the upstream. Only on a route with an `upstream_model`. | Yes |
| Stream end | `streamend.go` | Adds an error event to an event stream that broke off. | Only at the end |

When a wrapper can change the bytes, `Forward` removes `Content-Length` from the response.

One part of the chain does hold bytes: `retry` and `fallback` hold the answer of an attempt that they can still replace. See [`retry`](../middleware/README.md#retry).

### Model id in the response

A route can name the model under a different id for the upstream (`upstream_model`). On such a route, the model swap changes each `"model":"…"` field in the response body. It puts in the id by which the client knows the model. It works on the raw bytes of a stream or of a JSON document. It holds back only the few bytes at the end of a read that can be the start of the field.

The usage tee is inside the swap. Thus the usage tee reads the id that the upstream sent. The access line shows that id as `served_model` when it is different from the id of the client.

### Read timeout

The read timeout is one wait that each side gets in turn (`proxy/idlebody.go`):

1. The upstream gets the wait to send more of the body.
2. The client gets the wait to take the bytes that pathway read.

If one of the waits runs out, pathway cancels the hop. pathway names the cut for the side that was silent:

- `upstream_idle`: the upstream was silent. This cut counts against the target.
- `client_left`: the client was silent, or the client left. This cut does not count against the target.

A client that reads slowly uses none of the wait of the upstream.

A third value of the cut is `upstream`: the body of the upstream broke off with an error. This cut counts against the target.

The wait for the response headers is not part of this timer. The transport applies `upstream_read_timeout` to it. See [Failure behavior](#failure-behavior).

### Error event at the end of a broken stream

There is one exception to the rule that the client sees exactly the stream of the engine. It applies only at the end of a stream.

An event stream breaks off when a side is silent for `upstream_read_timeout`, or when the body of the upstream fails. If the client is still connected at that time, `proxy/streamend.go` does these steps:

1. It closes the event in progress: it adds the line ends that are missing after the last bytes.
2. It appends one error event in the shape of the surface.
3. It ends the stream cleanly.

```
data: {"error":{"message":"upstream went silent","type":"api_error"}}                              (OpenAI surface)

event: error
data: {"error":{"message":"upstream went silent","type":"api_error"},"type":"error"}               (/anthropic)
```

The message names the cause:

- `upstream went silent`: the upstream was silent for the timeout.
- `client stopped reading the stream`: the client was the silent side, and then came back.
- `upstream broke off the stream`: any other cause.

Without the error event, the client sees only a dropped connection, because the 200 went out long before.

`proxy/streamend.go` is outside the usage tee. Thus the error event changes nothing in how pathway reads usage and the `cut`: it reads them from the bytes of the upstream itself.

The error event has these limits:

- An event that was already cut in the middle of a line still reaches the client broken, before the error event.
- pathway cannot repair a body that is one JSON document in this way. That connection still drops.
- An upstream that ends a stream early but without an error gets no error event. pathway cannot tell that end from a normal end.

## Failure behavior

| Condition | What the client gets | Access line |
|---|---|---|
| The dial or the wait for the headers times out. | 504 `upstream timed out` | `failure_class=timeout`, `upstream_status=0` |
| The connection is refused or breaks before the headers, or the TLS handshake fails. | 502 `upstream unavailable` | `failure_class=transient`, `upstream_status=0` |
| The client leaves before the upstream answers. | Nothing. pathway records the status 499. | `failure_class=cancelled` |
| An event stream breaks off after the headers. | The status of the upstream, then an error event. See [Error event at the end of a broken stream](#error-event-at-the-end-of-a-broken-stream). | `cut` names the side |
| Any other body breaks off after the headers. | The status of the upstream, then a dropped connection. | `cut` names the side |
| The URL of the upstream does not parse, or has no host. | A 200 with an empty body. `Forward` writes the error line `unroutable target` and no answer. | `status=200`, `upstream_status=0` |

Notes on the table:

- The body of the 502 and the 504 has the error shape of the surface, with the type `api_error`.
- For the first two rows, `Forward` writes the warning `upstream hop failed` to the process log. A hop with no status counts as a failure of the target, unless the client left.
- `retry` or `fallback` can replace the answer of the first two rows with another attempt. See [`fallback`](../middleware/README.md#fallback).
- The last row is a fault in the pushed route. That hop also counts as a failure of the target.

## Constraints

- The usage tee must never change the response. It reads the bytes that pathway already copies. A metering feature that reorders or buffers a token stream is worse than no metering.
- `upstream_tls_verify` is one setting for every hop to an engine or an ingress. A hop to a vendor always verifies. See [TLS verification per target](#tls-verification-per-target).
- Keep the HTTP/2 ping. It stops a dead upstream connection from taking requests. See [HTTP/2 ping](#http2-ping).

### TLS verification per target

pathway decides for each hop if it verifies the certificate of the upstream (`transportFor` in `proxy.go`):

- A hop to a vendor (`kind: "provider"`) always verifies, because that request leaves the network of Grove with the API key of a vendor.
- A hop to an engine or an ingress verifies only if `upstream_tls_verify` is `true`. The default is `false`.
- The key of the transport pool holds the scheme, the host and the setting. Thus a verified hop and an unverified hop can never share a connection.
