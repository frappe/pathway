# service/transform: request body rewrites

## Purpose

This package rewrites the JSON body of a request before pathway sends the request to an upstream. Each rewrite is a transform with a name and its own list of endpoints. A transform runs only while the `transforms` list names it. pathway does not encode a body again if no transform changed it.

Main sections:

- [Layout](#layout)
- [When the chain runs](#when-the-chain-runs)
- [Transforms](#transforms)
- [Changes that the caller is told](#changes-that-the-caller-is-told)
- [Configuration](#configuration)
- [Operation](#operation)
- [Dropped field log](#dropped-field-log)

## Layout

| File | What it owns |
|---|---|
| `transform.go` | The `Request` interface, the registry, the `Chain` and the dropped field log. |
| `builtin.go` | `streamusage`. |
| `modelmap.go` | `modelmap`. |
| `servicetier.go` | `servicetier`. |
| `vendorfields.go` | `vendorfields`, and the drop of `speed`. |
| `cachesalt.go`, `cachekey.go` | The two cache partitions. |
| `*_test.go` | The tests. |

## When the chain runs

The `transform` stage of the gateway chain runs the transforms. An ingress has no such stage.

- The transforms run in the order of the `transforms` list. A later transform gets the body that an earlier transform changed.
- A transform runs only on the paths that its `Endpoints` names. The match is on the exact path, without the `/openai` or `/anthropic` prefix.
- The transforms run only on a body that is a JSON object. A multipart body and an upgrade request get no transform.
- The stage runs one time for each attempt, on a new copy of the body that the client sent. Thus a retry or a fallback to a different upstream gets the rewrites of that upstream.
- For an upgrade request, the stage itself puts the `upstream_model` of the route in the `model` query parameter.
- If a transform returns an error, the client gets 500 `gateway error`, and pathway logs `request transform failed`.

## Transforms

| Transform | What it does | Paths | In the default list |
|---|---|---|---|
| `modelmap` | Rewrites `model` to the `upstream_model` of the route. It does nothing if `upstream_model` is blank or the body has no `model`. | All | Yes |
| `streamusage` | Forces `stream_options.include_usage` on a streaming completion. See [streamusage](#streamusage). | `/v1/chat/completions`, `/v1/completions` | Yes |
| `servicetier` | Drops the `service_tier` of the caller on every hop, and reports it in `X-Grove-Changed`. See [servicetier](#servicetier). | All | Yes |
| `vendorfields` | Runs the rewrites that the upstream's type in the `vendor` package defines. See [vendorfields](#vendorfields). | `/v1/chat/completions`, `/v1/messages` | Yes |
| `cachesalt` | Sets the cache partition of an engine to the tenant. See [cachesalt](#cachesalt). | `/v1/chat/completions`, `/v1/messages` | No. On with `isolate_caches`. |
| `cachekey` | Sets the prompt-cache partition of a vendor to the tenant. See [cachekey](#cachekey). | `/v1/chat/completions`, `/v1/messages` | No. On with `isolate_caches`. |

### streamusage

`streamusage` changes a body only when `stream` is `true`.

- It sets `stream_options.include_usage` to `true`. It keeps the other options that the caller set in `stream_options`.
- It also sets `stream_options.continuous_usage_stats` to `true` for an upstream that accepts it, as the `vendor` package says (`UsagePerChunk`). These upstreams are the engines, Baseten and Morph.
- It does not set `continuous_usage_stats` if the route row has `usage_per_chunk` in its `skip_quirks`.

### servicetier

`servicetier` drops the `service_tier` of the caller on every hop and reports the change in `X-Grove-Changed`, as `service_tier=default`. The reason is that `service_tier` selects the price class of the vendor. The caller never selects the price class.

### vendorfields

`vendorfields` does these rewrites:

- On `/v1/messages`, it drops `speed` on a vendor hop, and reports `speed=default`.
- It removes each field that the type says pathway does not send to the vendor (`DroppedFields`), and reports `<field>=none`. An example is the run tags of Morph.
- It runs each rewrite of the upstream's type in the `vendor` package, in the order of that package. It uses `vendor.RewriteChat` on `/v1/chat/completions` and `vendor.RewriteMessages` on `/v1/messages`.
- It does not run a rewrite that the route row names in its `skip_quirks`.

`vendorfields` changes nothing on an engine hop. The other transforms do change the body for an engine. pathway logs a rename as a drop of the old name.

For the list of rewrites, see [The client interface](../vendor/README.md#the-client-interface) and [vendor_quirks.md](../vendor/vendor_quirks.md).

### cachesalt

`cachesalt` is not in the default list. `isolate_caches` adds it.

- On an engine hop, it sets the field that the engine's type names to the team of the key (`vendor.Engine.CacheKey`). For vLLM and SGLang, the field is `cache_salt`.
- If the caller sent a salt, the value is the caller's own salt with the prefix `<team>:`. If the salt of the caller is not a string, `cachesalt` changes nothing.
- On a vendor hop, it removes `cache_salt`. The partition of a vendor belongs to `cachekey`.

### cachekey

`cachekey` is not in the default list. `isolate_caches` adds it.

- On a vendor hop, it sets the prompt-cache partition of the vendor to the team of the key.
- The vendor's type names the field: `CacheKey`, or `MetadataCacheKey` on `/v1/messages`.
- If the caller sent a value, the value is the caller's own value with the prefix `<team>:`. If that value is not a string, `cachekey` changes nothing.

| Upstream | Field |
|---|---|
| OpenAI | `prompt_cache_key` |
| DeepSeek | `user_id`, and `metadata.user_id` on `/v1/messages` |
| Anthropic | No such field. |
| Baseten | No field. |
| Morph | No field. |
| An engine | Not set by `cachekey`. `cachesalt` sets it. |

## Changes that the caller is told

A transform reports a change that alters what the model does. The stage sends these reports to the client in the `X-Grove-Changed` header, as `field=value` pairs joined by `, `. A rename is not reported.

| Report | Cause |
|---|---|
| `service_tier=default` | `servicetier` dropped `service_tier`. |
| `speed=default` | `vendorfields` dropped `speed`. |
| `<field>=none` | `vendorfields` dropped a field of `DroppedFields`. |
| Other pairs, for example `reasoning_effort=none` | A rewrite of the `vendor` package. See [The client interface](../vendor/README.md#the-client-interface). |

The header describes the attempt that answered. The stage removes the header of an earlier attempt before each new one.

## Configuration

- A registered transform does not run automatically. It runs only while the `transforms` list names it.
- The default list is `modelmap`, `streamusage`, `servicetier`, `vendorfields` (`config.Defaults()`).
- `cachesalt` and `cachekey` are the per-tenant cache partitions. They are registered and off by default. The `isolate_caches` tunable appends both to the list, if the list does not have them.
- A name that is not registered stops pathway at startup. On a reload of the config file, pathway keeps the list that runs and logs `transform list rejected, keeping the running one`.

## Operation

### Add a request transform

A transform is for body rewrites only. It has the same structure as [a middleware](../../transport/http/middleware/README.md#add-a-middleware). This example is a full transform:

```go
func init() { Register(alias{}) }

type alias struct{}

func (alias) Name() string        { return "alias" }
func (alias) Endpoints() []string { return nil }  // nil = every path
func (alias) Apply(ctx Context, body Body) (bool, error) { … }  // bool = "I changed something"
```

1. Add a file in `internal/service/transform/`.
2. Define a type with the methods `Name`, `Endpoints` and `Apply`.
3. Register the type in `init`.
4. In `Endpoints`, return the exact paths that the transform applies to, for example `/v1/messages`. Each transform declares its own endpoint gate. Thus a new transform for `/v1/messages` does not change a shared check.
5. In `Apply`, return `false` when nothing changed. pathway forwards a body that no transform changed byte for byte, and does not encode it again.
6. To remove a field, delete it from the body. The chain writes the log line. See [Dropped field log](#dropped-field-log).
7. Add the name of the transform to the `transforms` list. See [Configuration](#configuration).

## Dropped field log

A transform that removes a field only deletes it. The chain writes the log line:

- After each transform that changed the body, the chain compares the top-level fields at the start of the chain with the fields that remain.
- It writes one Warn for each team and field in the life of the process: `request field dropped rid=… team=… field=… transform=…`. The `rid` is the first request that lost the field.
- The reason for the log line is that no upstream returns an error for a field that is absent.
- The line has the name of the field only, never the value.
- The chain looks at top-level fields only. A rewritten field is not a drop.
