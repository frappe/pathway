# service/transform: request body rewrites

## Purpose

This package rewrites the JSON body of a request before pathway sends the request to an upstream. Each rewrite is a transform with a name and its own list of endpoints. A transform runs only while the `transforms` list names it. pathway does not encode a body again if no transform changed it.

## Transforms

| Transform | What it does | In the default list |
|---|---|---|
| `modelmap` | Rewrites `model` to the `upstream_model` of the route. | Yes |
| `streamusage` | Forces `stream_options.include_usage` on a streaming completion. See [streamusage](#streamusage). | Yes |
| `servicetier` | Drops the `service_tier` of the caller on every hop, and reports it in `X-Grove-Changed`. See [servicetier](#servicetier). | Yes |
| `vendorfields` | Runs the rewrites that the upstream's type in the `vendor` package defines. See [vendorfields](#vendorfields). | Yes |
| `cachesalt` | Sets the cache partition of an engine to the tenant. See [cachesalt](#cachesalt). | No. On with `isolate_caches`. |
| `cachekey` | Sets the prompt-cache partition of a vendor to the tenant. See [cachekey](#cachekey). | No. On with `isolate_caches`. |

### streamusage

`streamusage` forces `stream_options.include_usage` on a streaming completion. It also forces `continuous_usage_stats` for an upstream that accepts it, as the `vendor` package says. These upstreams are the engines, Baseten and Morph.

### servicetier

`servicetier` drops the `service_tier` of the caller on every hop and reports the change in `X-Grove-Changed`. The reason is that `service_tier` selects the price class of the vendor. The caller never selects the price class.

### vendorfields

`vendorfields` does these rewrites:

- It runs each rewrite of the upstream's type in the `vendor` package, in the order of that package. It uses `vendor.RewriteChat` on `/v1/chat/completions` and `vendor.RewriteMessages` on `/v1/messages`.
- It drops `speed` on a vendor hop.
- It removes each field that the type says pathway does not send to the vendor (`DroppedFields`). An example is the run tags of Morph.

An engine gets the body as the client sent it. pathway logs a rename as a drop of the old name.

For the list of rewrites, see [The client interface](../vendor/README.md#the-client-interface) and [vendor_quirks.md](../vendor/vendor_quirks.md).

### cachesalt

`cachesalt` runs only when `isolate_caches` is on.

- On an engine hop, it sets the field that the engine's type names to the tenant (`vendor.Engine.CacheKey`). For vLLM and SGLang, the field is `cache_salt`.
- If the caller sent a salt, the value is the caller's own salt with the prefix `<team>:`.
- On a vendor hop, it removes the field. The partition of a vendor belongs to `cachekey`.

### cachekey

`cachekey` runs only when `isolate_caches` is on.

- On a vendor hop, it sets the prompt-cache partition of the vendor to the tenant.
- The vendor's type names the field: `CacheKey`, or `MetadataCacheKey` on `/v1/messages`.
- If the caller sent a value, the value is the caller's own value with the prefix `<team>:`.

| Upstream | Field |
|---|---|
| OpenAI | `prompt_cache_key` |
| DeepSeek | `user_id`, and `metadata.user_id` on `/v1/messages` |
| Anthropic | No such field. |
| Baseten | No field. Its affinity is a header. |
| An engine | Not set by `cachekey`. `cachesalt` sets it. |

## Configuration

- A registered transform does not run automatically. It runs only while the `transforms` list names it.
- The default list is `config.Defaults()`.
- `cachesalt` and `cachekey` are the per-tenant cache partitions. They are registered and off by default. The `isolate_caches` tunable appends both to the list.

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

1. Add a file in `service/transform/`.
2. Define a type with the methods `Name`, `Endpoints` and `Apply`.
3. Register the type in `init`.
4. In `Endpoints`, return the paths that the transform applies to. Each transform declares its own endpoint gate. Thus a new transform for `/v1/messages` does not change a shared check.
5. In `Apply`, return `false` when nothing changed. pathway forwards a body that no transform changed byte for byte, and does not encode it again.
6. To remove a field, delete it from the body. The chain writes the log line. See [Dropped field log](#dropped-field-log).
7. Add the name of the transform to the `transforms` list. See [Configuration](#configuration).

## Dropped field log

A transform that removes a field only deletes it. The chain writes the log line:

- The chain compares the fields that the caller sent with the fields that remain.
- It writes one Warn for each team and field: `request field dropped rid=… team=… field=… transform=…`.
- The reason for the log line is that no upstream returns an error for a field that is absent.
- The line has the name of the field only, never the value.
- The chain looks at top-level fields only. A rewritten field is not a drop.
