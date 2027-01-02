# The proxy

## Upstream connections

Kept open and reused. `proxy.Proxy` holds one `http.Transport` per target host and verification
setting, with Go's keep-alive: up to 64 idle connections per host, each closed after
`upstream_keepalive_timeout` (300s) unused.
`ForceAttemptHTTP2` is on, so a target that offers h2 — OpenAI, Anthropic and Baseten all do —
carries its concurrent requests as streams on one connection, whichever of the vendor's keys each
one dials with: the key is a header, not a connection. An HTTP/1.1 target takes one connection per
request in flight, out of the same pool.

A dial and a TLS handshake are paid only by the first request to a host after:

- a start or a binary upgrade;
- `upstream_keepalive_timeout` with no traffic to that host;
- a SIGUSR1 that changed a tunable a transport is built with (`upstream_read_timeout`,
  `upstream_keepalive_timeout`, `upstream_tls_verify`), because `Reconfigure` then drops the whole
  pool. Any other change keeps every connection.

The redial after an idle close resumes the TLS session of the connection before it: each transport
keeps a session cache of its own, so a session never crosses `verify`. A start, a binary upgrade
and a dropped pool begin with none and handshake in full. The pool size is not a tunable; it is
set in `proxy.transportFor`.

Each hop's events — connect, TLS handshake, request written, first response byte, body done — are
stamped off `net/http/httptrace` into `Outcome.Hop` and reach the access line as `hop`, with the whole
as `latency.upstream_ms`. The body's reads are counted on the way (`idleBody` tells the hop of each
one that brought bytes) and the longest silence between two of them kept: `hop.chunks` and
`hop.gap_max`, which is where a stream that stalled short of the read timeout shows. Where in the
stream it stalled is the timeline: with the `stream_timeline` tunable on the hop also keeps when each
read arrived and leaves one `stream timeline` line on the process log (`rid`, `target`, `cut`,
`reads_ms` as offsets from the first body byte). Off, nothing is kept, and the access line never
carries it: a line per request stays a fixed-size record. The trace rides the hop's context, which ReverseProxy clones into the outbound request and composes with
its own. Two callbacks can fire after `Forward` has returned (a dial outlives a cancelled request;
a body is still being written when the server answers early), so `Hop` is locked and held by
pointer.

An HTTP/2 connection that has delivered nothing for 15s is pinged, and closed if no answer comes
within another 90s (`PingAfter` and `PingTimeout` in `proxy.Options`). A quiet one that answers is
pinged again every 15s; one that does not gets the single ping, which TCP keeps retransmitting, so
a blip shorter than 90s costs nothing. That is what finds a connection that died without a FIN:
under traffic it is never idle, so the idle close never reaches it.

## Streaming

The response is never buffered. `FlushInterval: -1` pushes each write straight through, and the
usage scraper (`proxy/usagetee.go`) reads the bytes it is already copying and writes nothing back —
so the client sees exactly the stream the engine produced, at the engine's own pace.

The read timeout is one wait given to each side in turn (`proxy/idlebody.go`): the upstream to send
more of the body, then the client to take what was read. Whichever runs out, the upstream is let go,
and the cut is named for the side that was silent: `upstream_idle`, which counts against the target,
or `client_left`, which does not. A client that reads slowly uses up none of the upstream's wait.

A row may say otherwise of a client that is gone: `on_client_disconnect: "complete"`, set by the
control plane on a vendor's rows. The hop then has a context the client's leaving does not cancel,
and a write nobody takes is dropped where it would have failed the copy (`undelivered`), so the
upstream is read to its last byte and the usage it bills for is the usage metered. The cut is
still `client_left`. It runs for as long as the vendor writes: only its own silence, for
`upstream_read_timeout`, ends it early. A client that is still connected and reads nothing is cut
as before, and an upgrade is never completed: a realtime session is metered by its seconds, and
those end with the client.

One exception, at the end only. When an event stream breaks off — a side went silent for
`upstream_read_timeout`, or the upstream's body failed — while the client is still there, `proxy/streamend.go`
closes the event in progress and appends one error event in the surface's shape, the one its SDK
raises on, then ends the stream cleanly:

```
data: {"error":{"message":"upstream went silent","type":"api_error"}}                              (OpenAI surface)

event: error
data: {"error":{"message":"upstream went silent","type":"api_error"},"type":"error"}               (/anthropic)
```

`upstream went silent` for the timeout, `client stopped reading the stream` when the client was the
silent one and came back, `upstream broke off the stream` otherwise. Without it the
200 has long gone out and the client sees only a dropped connection. It sits outside the usage
scraper, so usage and the `cut` are read off the upstream's own bytes exactly as before. An event
already cut mid-line still reaches the client broken, ahead of the error. A body that is one JSON
document cannot be repaired this way and is still just dropped.

## Before changing something

- **The usage scraper must never modify the response.** It reads what it is already copying. A
  metering feature that reordered or buffered a token stream would be worse than no metering.
- **`upstream_tls_verify` is per target, not per listener.** That is the thing nginx could not do —
  `proxy_ssl_verify` is a per-location directive, so one self-signed box pinned verification off for
  every target sharing that location. Defaulted `false` for parity; it is a default, not a ceiling —
  and it is not a floor either: a `kind: "provider"` hop verifies whatever it is set to, because
  that request leaves our network carrying a vendor's own API key. The transport pool is keyed on
  the setting as well as the host, so the two can never share a connection.
- **The HTTP/2 ping is what stops a dead upstream connection eating requests.** One that dies
  quietly (no FIN, no RST) keeps taking new requests for as long as traffic keeps it busy: the
  idle close only runs on a connection with no request on it. Without the ping each request hangs
  until `upstream_read_timeout`, and the connection goes only when the kernel gives up
  retransmitting (about 15 minutes at Linux defaults). It is set through `Transport.HTTP2`, which
  needs Go 1.24 or later.
