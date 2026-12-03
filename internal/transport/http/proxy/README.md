# transport/http/proxy: the reverse proxy

## Purpose

The `proxy` package forwards an admitted request to its upstream and streams the response to the client. It keeps the upstream connections, measures each hop, and applies the read timeout. It does not select the upstream. The [middleware](../middleware/README.md) stages do that before `Forward` runs.

In this file, a hop is one exchange between pathway and an upstream for a request. A surface is the base path that a client uses: `/openai` or `/anthropic`.

## Upstream connections

pathway keeps upstream connections open and uses them again. `proxy.Proxy` holds one `http.Transport` for each pair of target host and verification setting. Each `http.Transport` uses the keep-alive of Go:

- It holds a maximum of 64 idle connections per host.
- It closes a connection that is unused for `upstream_keepalive_timeout` (300s).

`ForceAttemptHTTP2` is on. A target that offers h2 carries its concurrent requests as streams on one connection. OpenAI, Anthropic and Baseten all offer h2. The requests share the connection whichever key of the vendor each request uses, because the key is a header and not a connection. An HTTP/1.1 target uses one connection for each request in flight, from the same pool.

### Cost of a new connection

Only the first request to a host pays for a dial and a TLS handshake, and only after one of these events:

- A start or a binary upgrade.
- `upstream_keepalive_timeout` passes with no traffic to that host.
- A SIGUSR1 changes any tunable, because `Reconfigure` drops the whole pool.

Each of these events causes a full handshake, because no TLS session cache is set. The pool size is not a tunable. It is set in `proxy.transportFor`.

### HTTP/2 ping

pathway pings an HTTP/2 connection that delivers nothing for 15s. If no answer comes within a further 90s, pathway closes the connection. The two values are `PingAfter` and `PingTimeout` in `proxy.Options`.

- A quiet connection that answers gets a new ping every 15s.
- A connection that does not answer gets one ping only. TCP continues to retransmit that ping, so an interruption shorter than 90s has no effect.

The ping finds a connection that died without a FIN or an RST. Such a connection continues to take new requests while traffic keeps it busy. The idle close does not reach it, because that close runs only on a connection with no request on it.

Without the ping, each request on that connection hangs until `upstream_read_timeout`. The connection goes away only when the kernel stops the retransmission, which is about 15 minutes at the Linux defaults.

pathway sets the ping through `Transport.HTTP2`. For this reason, `go.mod` asks for Go 1.24.

## Hop timing

pathway records the events of each hop from `net/http/httptrace` into `Outcome.Hop`. The events are: connect, TLS handshake, request written, first response byte, and body done. The events go to the access line as `hop`. The time of the full hop goes there as `latency.upstream_ms`.

pathway also counts the reads of the body as they pass. `idleBody` tells the hop about each read that brought bytes, and the hop keeps the longest silence between two such reads. The results are `hop.chunks` and `hop.gap_max`. A stream that stalled for less than the read timeout shows in `hop.gap_max`.

### Stream timeline

The stream timeline shows where in the stream a stall occurred.

- If the `stream_timeline` tunable is on, the hop also keeps the arrival time of each read. pathway then writes one `stream timeline` line to the process log. The line has the fields `rid`, `target`, `cut` and `reads_ms`. `reads_ms` holds offsets from the first body byte.
- If the tunable is off, pathway keeps nothing.

The access line never carries the timeline, so that the one line per request stays a record of fixed size.

### Trace callbacks

The trace is on the context of the hop. ReverseProxy clones that context into the outbound request and composes the trace with its own. Two callbacks can run after `Forward` returns:

- A dial continues after its request is cancelled.
- A body is still being written when the server answers early.

For this reason, `Hop` has a lock and `Outcome` holds it by pointer.

## Streaming

pathway never buffers the response. `FlushInterval: -1` sends each write to the client immediately. The usage tee (`proxy/usagetee.go`) reads the bytes that pathway already copies, and writes nothing back. Thus the client sees exactly the stream that the engine produced, at the speed of the engine.

### Read timeout

The read timeout is one wait that each side gets in turn (`proxy/idlebody.go`):

1. The upstream gets the wait to send more of the body.
2. The client gets the wait to take the bytes that pathway read.

If one of the waits runs out, pathway releases the upstream. pathway names the cut for the side that was silent:

- `upstream_idle`: the upstream was silent. This cut counts against the target.
- `client_left`: the client was silent. This cut does not count against the target.

A client that reads slowly uses none of the wait of the upstream.

### Error event at the end of a broken stream

There is one exception to the rule that the client sees exactly the stream of the engine. It applies only at the end of a stream.

An event stream breaks off when a side is silent for `upstream_read_timeout`, or when the body of the upstream fails. If the client is still connected at that time, `proxy/streamend.go` does these steps:

1. It closes the event in progress.
2. It appends one error event in the shape of the surface. This is the event that makes the SDK of that surface raise an error.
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

The error event has two limits:

- An event that was already cut in the middle of a line still reaches the client broken, before the error event.
- pathway cannot repair a body that is one JSON document in this way. That connection still drops.

## Constraints

- The usage tee must never change the response. It reads the bytes that pathway already copies. A metering feature that reorders or buffers a token stream is worse than no metering.
- `upstream_tls_verify` applies per target, not per listener. See [TLS verification per target](#tls-verification-per-target).
- Keep the HTTP/2 ping. It stops a dead upstream connection from taking requests. See [HTTP/2 ping](#http2-ping).

### TLS verification per target

`upstream_tls_verify` applies per target, not per listener. nginx cannot do this. Its `proxy_ssl_verify` is a directive per location, so one self-signed box turns verification off for every target that shares that location.

- The default is `false`, for parity with nginx.
- The value is a default, not an upper limit and not a lower limit. A hop with `kind: "provider"` verifies whatever the value is, because that request leaves our network with the API key of a vendor.
- The key of the transport pool holds the setting and the host. Thus a verified hop and an unverified hop can never share a connection.
