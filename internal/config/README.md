# config: environment and tunables

## Purpose

This package reads the configuration of pathway from two sources that have different lifetimes. The environment holds identity, secrets, sockets and paths, and a change needs a restart. The tunables file holds the values that an operator changes while pathway runs, and pathway reads it again on SIGUSR1. The two sources are disjoint: no setting is in both.

Main sections:

- [Environment](#environment)
- [Tunables](#tunables)
- [Failure behavior](#failure-behavior)
- [Constraints](#constraints)

## Configuration

### Environment

pathway reads the environment one time, when it starts (`Load` in `config.go`). It removes the spaces around each value. On a box that Grove deploys, the systemd unit loads the environment from `/etc/pathway/agent.env`.

| Name | Default | Meaning |
|---|---|---|
| `GROVE_ADMIN_TOKEN` | none | Required. pathway refuses to start without it. |
| `GROVE_INGRESS_ID` | blank | If it is set, the mode is ingress. If it is blank, the mode is gateway. |
| `GROVE_GATEWAY_ID` | The short host name | The name of this gateway in the startup line. If this and `GROVE_INGRESS_ID` are both set, pathway refuses to start. |
| `GROVE_INGRESS_TOKEN` | blank | Required on an ingress. A blank token there would refuse every gateway, so pathway refuses to start. |
| `GROVE_GATEWAY_REGION` | blank | The region of this gateway. `PickRoute` prefers a route in this region. |
| `GROVE_GATEWAY_GEOGRAPHY` | blank | The geography of this gateway. pathway refuses a key that is pinned to a different geography. See [`GROVE_GATEWAY_GEOGRAPHY`](#grove_gateway_geography). |
| `GROVE_REDIS_ADDR` | `127.0.0.1:6379` | The address of the store. pathway does not start if the store does not answer a ping. |
| `GROVE_REDIS_PASSWORD` | blank | The password of the store. If it is blank, pathway sends no AUTH. |
| `GROVE_LISTEN_HTTP`, `GROVE_LISTEN_HTTPS` | blank | The listen addresses, for example `127.0.0.1:8080`. At least one is required. See [Listen addresses](#listen-addresses). |
| `GROVE_PUBLIC_HOST` | blank | The shared name on which customer traffic arrives. `/grove-admin` does not answer on this name. See [Host names](#host-names). |
| `GROVE_SELF_HOST` | blank | The name of this box. It does not limit `/grove-admin` to this name. See [Host names](#host-names). |
| `GROVE_TLS_CERT`, `GROVE_TLS_KEY` | blank | The paths of the certificate and its key. See [Listen addresses](#listen-addresses). |
| `GROVE_ACCESS_LOG` | blank | The file for the per-request line. If it is blank, the line goes to the process log on stdout. |
| `GROVE_ERROR_LOG` | blank | A file that gets a copy of each process log line at `warn` or above. If it is blank, those lines go to stdout only. |
| `GROVE_PAYLOAD_LOG` | blank | The file for prompts and outputs. See [`GROVE_PAYLOAD_LOG`](#grove_payload_log). |
| `GROVE_CONFIG` | `/etc/pathway/config.json` | The path of the tunables file. |
| `GROVE_PID_FILE` | blank | Optional. The path of a PID file. |

If `GROVE_ACCESS_LOG` is blank, the access line is a process log line at level `info`. A `log_level` of `warn` or `error` then hides it.

#### Listen addresses

| Variables that are set | Result |
|---|---|
| `GROVE_LISTEN_HTTPS`, `GROVE_TLS_CERT` and `GROVE_TLS_KEY` | pathway serves everything with TLS on `GROVE_LISTEN_HTTPS`. If `GROVE_LISTEN_HTTP` is also set, that address serves `/healthz` and redirects every other path to HTTPS with a 301. |
| `GROVE_LISTEN_HTTP`, and one of the three above is blank | pathway serves everything in clear text on `GROVE_LISTEN_HTTP`. It does not listen on `GROVE_LISTEN_HTTPS`. |
| Neither listen address | pathway refuses to start. |

pathway reads the certificate and the key at startup, and does not start if it cannot load them. After that, it reads both files again when the modification time of the certificate file changes. It makes this check at most one time each second, during a TLS handshake. If the new files do not load, pathway writes a warning and keeps the certificate that it has.

#### Host names

The listener selects a handler by the `Host` of the request and the path (`Handlers` in `transport/http/listeners.go`):

- `/healthz` answers on every name.
- The data path answers on every name.
- `/grove-admin/` answers on every name except `GROVE_PUBLIC_HOST`. This includes `GROVE_SELF_HOST`, the IP address of the box, and a name that pathway does not know. The admin token is the only guard in pathway.
- On `GROVE_PUBLIC_HOST`, every path except `/healthz` goes to the data path. Thus a gateway answers `/grove-admin/` there with a 404.

The rule for `GROVE_PUBLIC_HOST` applies only if the variable is set and is not the same as `GROVE_SELF_HOST`. If the two are the same, or `GROVE_PUBLIC_HOST` is blank, `/grove-admin/` answers on every name. `GROVE_SELF_HOST` has no other effect.

#### `GROVE_GATEWAY_GEOGRAPHY`

`GROVE_GATEWAY_GEOGRAPHY` is the geography of this gateway. If a key is pinned to a different geography, pathway returns 403 `this key is restricted to geography <g>`. `<g>` is the geography of the key. If the variable is blank, pathway refuses every pinned key. The refusal applies to inference requests, to the model lists and to `/v1/key/balance`.

#### `GROVE_PAYLOAD_LOG`

`GROVE_PAYLOAD_LOG` is the file for the prompts and outputs of the keys whose team has `log_payloads` set. This is customer content. Thus it has its own file and its own retention. The logrotate rule of Grove keeps it for 7 days. The same file keeps the access log and the error log for 14 days. If the variable is blank, `payloadlog` is off for the whole box. See [Payload log](../transport/http/middleware/README.md#payload-log).

### Tunables

The tunables are in a JSON file at the path in `GROVE_CONFIG`. pathway reads the file again when it gets SIGUSR1. This example shows each tunable with its default value. The `middleware` list in the example is the built-in order of a gateway:

```json
{
  "log_level": "info",
  "middleware": ["recover", "accesslog", "drain", "auth", "quota", "body", "modelaccess",
                 "payloadlog", "route", "meter", "fallback", "retry", "transform", "upstreamauth"],
  "transforms": ["modelmap", "streamusage", "servicetier", "vendorfields"],
  "synthetic_session_ttl": "0s",
  "capacity_wait": "0s",
  "max_body_bytes": 33554432,
  "upstream_read_timeout": "600s",
  "upstream_tls_verify": false,
  "upstream_keepalive_timeout": "300s",
  "drain_timeout": "630s",
  "lame_duck": "5s",
  "upgrade_timeout": "30s",
  "usage_retention": "72h",
  "usage_spool": "/var/lib/pathway/usage-spool.jsonl",
  "usage_spool_max_bytes": 1073741824,
  "maintenance": false,
  "isolate_caches": false,
  "stream_timeline": false
}
```

These rules apply to the file:

- Every field is optional. An omitted field has its default, at startup and at each reload. A reload does not keep the value that ran before.
- If the file is missing, every tunable has its default. An empty file is a fault: the smallest valid file is `{}`.
- A duration is a string with a unit, for example `"30m"`, `"600s"` or `"0s"`. A blank string selects the default. A negative duration is a fault.
- For `max_body_bytes` and `usage_spool_max_bytes`, 0 selects the default and a negative number is a fault.
- For `upstream_read_timeout`, `upstream_keepalive_timeout`, `drain_timeout` and `upgrade_timeout`, `"0s"` also selects the default.
- An empty `middleware` list selects the built-in order. An empty `transforms` list turns off every transform.

pathway applies a reload as follows:

- Most tunables take effect on the next request, or on the next use.
- `drain_timeout` and `lame_duck` are read when a shutdown starts.
- `upgrade_timeout` is read only at startup. A reload shows it as changed, and the new value applies only to a new process.
- A reload that changes at least one tunable also drops the pool of upstream connections. Requests in progress finish on their connection, and the next request to each upstream dials again.

| Name | Default | Meaning |
|---|---|---|
| `log_level` | `"info"` | The level of the process log: `debug`, `info`, `warn` or `error`. |
| `middleware` | The built-in order for the mode | The middleware chain of the data path, in order. The list replaces the whole built-in chain. See [middleware](../transport/http/middleware/README.md#add-a-middleware). |
| `transforms` | `["modelmap", "streamusage", "servicetier", "vendorfields"]` | The request transforms, in order. See [transform](../service/transform/README.md). |
| `synthetic_session_ttl` | `"0s"` | How long pathway pins a caller that names no session to one engine. See [`synthetic_session_ttl`](#synthetic_session_ttl). |
| `capacity_wait` | `"0s"` | How long a request waits for a slot before pathway returns 429. See [`capacity_wait`](#capacity_wait). |
| `max_body_bytes` | `33554432` | The maximum size of a request body, in bytes (32 MiB). A larger body gets 413. |
| `upstream_read_timeout` | `"600s"` | How long an upstream can stay silent. `"0s"` selects the default. See [`upstream_read_timeout`](#upstream_read_timeout). |
| `upstream_tls_verify` | `false` | If `true`, pathway verifies the certificate of an engine or an ingress. pathway always verifies the certificate of a vendor. |
| `upstream_keepalive_timeout` | `"300s"` | How long pathway keeps an unused upstream connection. See [`upstream_keepalive_timeout`](#upstream_keepalive_timeout). |
| `drain_timeout` | `"630s"` | At shutdown, how long the running requests get to finish. See [Signals](../transport/http/README.md#signals). |
| `lame_duck` | `"5s"` | At shutdown, how long pathway continues to accept requests and answers 503. See [Signals](../transport/http/README.md#signals). |
| `upgrade_timeout` | `"30s"` | At an upgrade, how long the old process waits for the new process to become ready. Read at startup only. See [Signals](../transport/http/README.md#signals). |
| `usage_retention` | `"72h"` | How long the store keeps a usage drain after Grove acknowledges it. See [provisioning](../service/provisioning/README.md#usage-pull). |
| `usage_spool` | `"/var/lib/pathway/usage-spool.jsonl"` | The file that holds usage while the store does not answer. See [The spool](../service/metering/README.md#the-spool). |
| `usage_spool_max_bytes` | `1073741824` | The maximum size of the spool file, in bytes. See [The spool](../service/metering/README.md#the-spool). |
| `maintenance` | `false` | If `true`, pathway refuses new data requests. See [`maintenance`](#maintenance). |
| `isolate_caches` | `false` | If `true`, each tenant has its own prompt-cache partition. See [`isolate_caches`](#isolate_caches). |
| `stream_timeline` | `false` | If `true`, pathway logs when each read of an upstream body arrived. See [`stream_timeline`](#stream_timeline). |

Three upstream settings are not tunables. They are constants in `transport/http/proxy/proxy.go`:

- The dial timeout is 10 seconds.
- pathway sends an HTTP/2 ping after 15 seconds of silence on a connection.
- The ping timeout is 90 seconds.

#### `synthetic_session_ttl`

`synthetic_session_ttl` applies to a request that names no session: no `X-Grove-Session` header and no `user` field. It applies to a model on an engine or an ingress. A vendor route has no session.

| Value | Behavior |
|---|---|
| `0s` | pathway balances every such request across the engines. |
| More than 0, for example `30m` | pathway pins each pair of key and model to one engine for that time, as in a fleet with a single placement. |

If balancing causes a problem, set `30m`. That is also the time for which pathway pins a session that the caller names.

#### `capacity_wait`

`capacity_wait` is how long a request waits for a slot when every upstream of its model is at its `capacity`. After that time, pathway returns 429. With `0s`, pathway refuses immediately.

- While the request waits, pathway claims nothing and bills nothing. It reads the in-flight counts again each 50 ms.
- If the client leaves, the wait stops.
- pathway never counts a vendor row, and a vendor row has no cap in pathway. The 429 of the vendor is its cap.
- An ingress does not wait. It returns 429 `at-capacity` immediately.

#### `upstream_read_timeout`

`upstream_read_timeout` limits how long an upstream can stay silent. It does not limit the length of a request. It applies to the wait for the response headers, and to each wait for more of the body after the headers. It does not apply to the dial, which has a fixed limit of 10 seconds.

- A model that thinks for 10 minutes before its first token needs a higher value.
- A stream that sends data for 1 hour does not.

The result depends on when the time runs out:

| When | Result |
|---|---|
| Before the headers | pathway returns 504 `upstream timed out`. A dial that times out gives the same answer. |
| After the headers | pathway cuts the hop, and the access line shows `cut=upstream_idle`. An event stream ends with an error event. Any other body stops before its end. See [Streaming](../transport/http/proxy/README.md#streaming). |

In both cases the access line shows `failure_class=timeout`.

If a client reads none of a body, pathway waits the same time and then releases the upstream. The client caused this cut, so the access line shows `cut=client_left`.

#### `upstream_keepalive_timeout`

`upstream_keepalive_timeout` is how long pathway keeps an unused upstream connection. After that time, the first request to that upstream host needs a new dial and a new TLS handshake.

- If an upstream closes idle connections sooner, the limit of the upstream applies. Thus a value above the idle close time of the vendor has no effect.
- The value `0s` selects the default. It does not mean "never".
- See [Constraints](#constraints) before you write this key to a box with an older binary.

#### `maintenance`

If `maintenance` is `true`, pathway does these things:

- It refuses every new data request with 503 `gateway is under maintenance, retry shortly` and `Retry-After: 30`. The error type is `maintenance`.
- It answers `/healthz` with 503 `maintenance`.
- It lets the requests that already run finish.
- It continues to serve `/grove-admin`.

The setting is in the file. Thus a box that restarts in maintenance is still in maintenance after the restart. If the key is not in the file, or the file is missing, maintenance is off.

Grove calls `GET /grove-admin/in-flight` to learn when the box is idle. The answer has two fields:

```json
{"maintenance": true, "in_flight": 0}
```

`in_flight` is the number of requests that are past the drain check of the `drain` stage at this moment.

See [Constraints](#constraints) before you write this key to a box with an older binary.

#### `isolate_caches`

If `isolate_caches` is `true`, pathway appends `cachesalt` and `cachekey` to `transforms`, unless the list already names them. The two transforms give each team its own prompt-cache partition:

- `cachesalt` sets `cache_salt` on a request to an engine or an ingress.
- `cachekey` sets the cache field of a vendor, for the vendor types that have one: OpenAI (`prompt_cache_key`) and DeepSeek (`user_id`).
- For the vendor types Anthropic, Baseten and Morph, and for a vendor that pathway does not know, the setting changes nothing.

Both transforms apply only to `/v1/chat/completions` and `/v1/messages`. See [transform](../service/transform/README.md).

The setting is a boolean, not two names in the `transforms` list. Reason: Grove writes no `transforms` list, because a list would fix the order and a newer binary could not change it.

#### `stream_timeline`

If `stream_timeline` is `true`, pathway writes one `stream timeline` line to the process log for each upstream hop.

- The line holds the time at which each read of the body arrived, in `reads_ms`. The values are offsets from the first body byte, in milliseconds.
- The line also holds `rid`, `target` and `cut`. `rid` is blank for a hop to a vendor.
- The line has the level `info`. A `log_level` of `warn` or `error` hides it.
- The line shows where in a stream a stall occurred. `hop.gap_max` on the access line shows only the size of the stall.

If the setting is `false`, pathway keeps none of this data. The access line never holds it.

This is a tunable and not a log level. Reason: the line is the only per-request record that does not have a fixed size.

## Failure behavior

pathway rejects a tunables file that has one of these faults:

- JSON that does not parse, or an empty file
- an unknown key
- a value of the wrong JSON type
- a duration that does not parse, or a negative duration
- a `log_level` that is not one of the four levels
- a negative `max_body_bytes` or `usage_spool_max_bytes`

What pathway does with a rejected file depends on the time:

| Time | Result |
|---|---|
| Startup | pathway does not start. |
| Reload (SIGUSR1) | pathway writes the error line `tunables rejected, keeping the running configuration` and changes nothing. |

A name in `middleware` or `transforms` that is not registered is a different case. The file itself is valid.

| Time | Result |
|---|---|
| Startup | pathway does not start. |
| Reload (SIGUSR1) | pathway writes an error line and keeps the running chain or the running transform list. It applies every other tunable of the file. |

The parsing is strict by design. If pathway replaced a bad value with its default, the operator would believe that the change took effect.

## Constraints

- A binary rejects a file that has a key that the binary does not know. Thus a key must reach a box only after a binary that knows the key.
- For this reason, the `config.json` template of Grove writes `maintenance`, `isolate_caches`, `usage_retention` and `upstream_keepalive_timeout` only when they are set. It never writes `middleware` or `transforms`.
