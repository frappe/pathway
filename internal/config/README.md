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

pathway reads the environment when it starts. The environment file is `/etc/pathway/agent.env`.

| Name | Default | Meaning |
|---|---|---|
| `GROVE_ADMIN_TOKEN` | none | Required. pathway refuses to start without it. |
| `GROVE_GATEWAY_ID`, `GROVE_INGRESS_ID` | blank | Select the mode: gateway or ingress. If both are set, pathway refuses to start. |
| `GROVE_INGRESS_TOKEN` | blank | Required on an ingress. A blank token there would refuse every gateway, so pathway refuses to start. |
| `GROVE_GATEWAY_REGION` | blank | The region of this gateway. `PickRoute` prefers this region. |
| `GROVE_GATEWAY_GEOGRAPHY` | blank | The geography of this gateway. pathway refuses a key that is pinned to a different geography. See [`GROVE_GATEWAY_GEOGRAPHY`](#grove_gateway_geography). |
| `GROVE_REDIS_ADDR` | `127.0.0.1:6379` | The address of the store. For a shared store, set the private address of the store. |
| `GROVE_REDIS_PASSWORD` | blank | The `requirepass` of the shared store. If it is blank, pathway sends no AUTH. |
| `GROVE_LISTEN_HTTP`, `GROVE_LISTEN_HTTPS` | blank | The listen addresses of the data path, for example `127.0.0.1:8080`. At least one is required. |
| `GROVE_PUBLIC_HOST` | blank | The shared name on which customer traffic arrives. |
| `GROVE_SELF_HOST` | blank | The name of this box. pathway serves `/grove-admin` on this name. |
| `GROVE_TLS_CERT`, `GROVE_TLS_KEY` | blank | The fleet wildcard certificate and its key. pathway reloads them from disk when they change. |
| `GROVE_ACCESS_LOG` | blank | The file for the per-request line. If it is blank, the line goes to stdout. |
| `GROVE_ERROR_LOG` | blank | A file that gets a copy of each process log line at Warn or above. If it is blank, those lines go to stdout only. |
| `GROVE_PAYLOAD_LOG` | blank | The file for prompts and outputs. See [`GROVE_PAYLOAD_LOG`](#grove_payload_log). |
| `GROVE_CONFIG` | `/etc/pathway/config.json` | The path of the tunables file. |
| `GROVE_PID_FILE` | blank | Optional. The path of a PID file. |

#### `GROVE_GATEWAY_GEOGRAPHY`

`GROVE_GATEWAY_GEOGRAPHY` is the geography of this gateway. If a key is pinned to a different geography, pathway returns 403 `this key is restricted to geography <g>`. If the variable is blank, pathway refuses every pinned key. The refusal applies to inference requests and to `/v1/models`.

#### `GROVE_PAYLOAD_LOG`

`GROVE_PAYLOAD_LOG` is the file for the prompts and outputs of the keys that have `log_payloads` set. This is customer content. Thus it has its own file and its own retention. If the variable is blank, `payloadlog` is off for the whole box.

### Tunables

The tunables are in a JSON file at the path in `GROVE_CONFIG`. pathway reads the file again when it gets SIGUSR1. This example shows each tunable with its default value:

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

Every field is optional. An omitted field keeps its default. If the file is missing, every tunable has its default. A duration is a string with a unit, for example `"30m"`, `"600s"` or `"0s"`.

| Name | Default | Meaning |
|---|---|---|
| `log_level` | `"info"` | The level of the process log: `debug`, `info`, `warn` or `error`. |
| `middleware` | The built-in order for the mode | The middleware chain of the data path, in order. The example shows the gateway order. See [middleware](../transport/http/middleware/README.md). |
| `transforms` | `["modelmap", "streamusage", "servicetier", "vendorfields"]` | The request transforms, in order. See [transform](../service/transform/README.md). |
| `synthetic_session_ttl` | `"0s"` | How long pathway pins a caller that names no session to one engine. See [`synthetic_session_ttl`](#synthetic_session_ttl). |
| `capacity_wait` | `"0s"` | How long a request waits for a slot before pathway returns 429. See [`capacity_wait`](#capacity_wait). |
| `max_body_bytes` | `33554432` | The maximum size of a request body, in bytes. A larger body gets 413. |
| `upstream_read_timeout` | `"600s"` | How long an upstream can stay silent. See [`upstream_read_timeout`](#upstream_read_timeout). |
| `upstream_tls_verify` | `false` | If `true`, pathway verifies the certificate of an engine or an ingress. pathway always verifies the certificate of a vendor. |
| `upstream_keepalive_timeout` | `"300s"` | How long pathway keeps an unused upstream connection. See [`upstream_keepalive_timeout`](#upstream_keepalive_timeout). |
| `drain_timeout` | `"630s"` | At shutdown, how long the running requests get to finish. See [Signals](../transport/http/README.md#signals). |
| `lame_duck` | `"5s"` | At shutdown, how long pathway continues to accept requests and answers 503. See [Signals](../transport/http/README.md#signals). |
| `upgrade_timeout` | `"30s"` | At an upgrade, how long the old process waits for the new process to become ready. See [Signals](../transport/http/README.md#signals). |
| `usage_retention` | `"72h"` | How long the store keeps a usage drain after Grove acknowledges it. See [provisioning](../service/provisioning/README.md#usage-pull). |
| `usage_spool` | `"/var/lib/pathway/usage-spool.jsonl"` | The file that holds usage while the store does not answer. See [The spool](../service/metering/README.md#the-spool). |
| `usage_spool_max_bytes` | `1073741824` | The maximum size of the spool file, in bytes. See [The spool](../service/metering/README.md#the-spool). |
| `maintenance` | `false` | If `true`, pathway refuses new data requests. See [`maintenance`](#maintenance). |
| `isolate_caches` | `false` | If `true`, each tenant has its own prompt-cache partition. See [`isolate_caches`](#isolate_caches). |
| `stream_timeline` | `false` | If `true`, pathway logs when each read of an upstream body arrived. See [`stream_timeline`](#stream_timeline). |

#### `synthetic_session_ttl`

`synthetic_session_ttl` applies to a caller that names no session of its own.

| Value | Behavior |
|---|---|
| `0s` | pathway balances every such caller across the engines. |
| `30m` | pathway pins each API key to one engine, as in a fleet with a single placement. |

If balancing causes a problem, set `30m`.

#### `capacity_wait`

`capacity_wait` is how long a request waits for a slot when every upstream of its model is at its `capacity`. After that time, pathway returns 429. With `0s`, pathway refuses immediately.

- While the request waits, pathway claims nothing and bills nothing.
- If the client leaves, the wait stops.
- pathway never counts a vendor row, and a vendor row has no cap in pathway. The 429 of the vendor is its cap.

#### `upstream_read_timeout`

`upstream_read_timeout` limits how long an upstream can stay silent. It does not limit the length of a request. It applies to the wait for the response headers, and to each wait for more of the body after the headers.

- A model that thinks for 10 minutes before its first token needs a higher value.
- A stream that sends data for 1 hour does not.

The result depends on when the time runs out:

| When | Result |
|---|---|
| Before the headers | pathway returns 504 `upstream timed out`. |
| After the headers | An event stream ends with an error event, and the access line shows `cut=upstream_idle`. See [Streaming](../transport/http/proxy/README.md#streaming). |

In both cases the access line shows `failure_class=timeout`.

If a client reads none of a body, pathway waits the same time and then releases the upstream. The client caused this cut, so the access line shows `cut=client_left`.

#### `upstream_keepalive_timeout`

`upstream_keepalive_timeout` is how long pathway keeps an unused upstream connection. After that time, the first request to that upstream host needs a new dial and a new TLS handshake.

- If an upstream closes idle connections sooner, the limit of the upstream applies. Thus a value above the idle close time of the vendor has no effect.
- The value `0s` selects the default. It does not mean "never".
- See [Constraints](#constraints) before you write this key to a box with an older binary.

#### `maintenance`

If `maintenance` is `true`, pathway does these things:

- It refuses every new data request with 503 `maintenance` and `Retry-After: 30`.
- It fails `/healthz`.
- It lets the requests that already run finish.

The setting is in the file. Thus a box that restarts in maintenance is still in maintenance after the restart.

Grove calls `GET /grove-admin/in-flight` to learn when the box is idle. The answer is `{"maintenance", "in_flight"}`.

See [Constraints](#constraints) before you write this key to a box with an older binary.

#### `isolate_caches`

If `isolate_caches` is `true`, every tenant gets its own prompt-cache partition, on an engine and at a vendor. To do this, pathway appends `cachesalt` and `cachekey` to `transforms`. See [transform](../service/transform/README.md).

The setting is a boolean, not two names in the `transforms` list. Reason: Grove writes no `transforms` list, because a list would fix the order and a newer binary could not change it.

#### `stream_timeline`

If `stream_timeline` is `true`, pathway writes one `stream timeline` line to the process log for each upstream hop.

- The line holds the time at which each read of the body arrived, in `reads_ms`. The values are offsets from the first body byte.
- The line also holds `rid`, `target` and `cut`.
- The line shows where in a stream a stall occurred. `hop.gap_max` on the access line shows only the size of the stall.

If the setting is `false`, pathway keeps none of this data. The access line never holds it.

This is a tunable and not a log level. Reason: the line is the only per-request record that does not have a fixed size.

## Failure behavior

pathway applies the tunables file whole or not at all. pathway rejects a file that has one of these faults:

- JSON that does not parse
- an unknown key
- a duration that does not parse
- a middleware name that is not registered

If pathway rejects a file, it writes one error line and keeps the running configuration. Nothing changes.

The parsing is strict by design. If pathway replaced a bad value with its default, the operator would believe that the change took effect.

## Constraints

- An older binary rejects a file that contains `upstream_keepalive_timeout` or `maintenance`, because the key is an unknown field for it. Write these keys only after this release is on the box.
