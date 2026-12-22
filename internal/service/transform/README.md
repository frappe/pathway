# Transforms

## Add a request transform

Body rewrites specifically. Same shape as [a middleware](../../transport/http/middleware/README.md#add-a-middleware), in `service/transform/`:

```go
func init() { Register(alias{}) }

type alias struct{}

func (alias) Name() string        { return "alias" }
func (alias) Endpoints() []string { return nil }  // nil = every path
func (alias) Apply(ctx Context, body Body) (bool, error) { … }  // bool = "I changed something"
```

Each transform declares its own endpoint gate, so adding one for `/v1/messages` does not mean
editing a shared check. Return `false` when nothing changed — a body no transform touched is
forwarded byte-for-byte rather than re-encoded.

Registered is not running: a transform runs only while the `transforms` list names it, and the
default list is `config.Defaults()`. Two are registered and off by default, the per-tenant cache
partitions `cachesalt` and `cachekey`: the `isolate_caches` tunable appends both.

**A dropped field is logged for you.** A transform that removes a field just deletes it; the chain
compares what the caller sent with what is left and writes one Warn per user and field —
`request field dropped user=… field=… transform=…` — since nothing upstream errors on a field that
is not there. The name only, never the value. Top-level fields; a rewritten one is not a drop.

| transform | what it does |
|---|---|
| `providerbody` | writes each field the route row sets (`body`, a Model Provider's Extra Body rows): the row's value replaces the caller's, who is told (`X-Grove-Changed: inference_geo=us`), and a row with `add_if_absent` goes on a request without the field too, of which nobody is told. First in the chain, so the gateway's own `model` and `stream_options` land on top |
| `modelmap` | rewrites `model` to the route's `upstream_model` |
| `streamusage` | forces `stream_options.include_usage` on a streaming completion, and `continuous_usage_stats` beside it for an upstream the `vendor` package says takes it (our engines, Baseten) |
| `servicetier` | drops a caller's `service_tier` on every hop, and says so in `X-Grove-Changed`: it picks the vendor's price class, which is never the caller's to choose. Not a tier the route row sets (`body`): that one is the operator's, written by `providerbody` |
| `fallbackeffort` | on a fallback that lists its reasoning efforts (`supported_reasoning_efforts`) and lacks the one the request names: writes the model's `fallback_reasoning_effort` in its place, in whichever of `reasoning_effort`, `reasoning.effort` and `output_config.effort` the caller sent, or removes it when the model has none, and says so in `X-Grove-Changed` (`reasoning_effort=high`, `reasoning_effort=default`). The model asked for is never rewritten: `route` refuses it. Before `vendorfields`, which reads whether the caller named an effort |
| `vendorfields` | runs each rewrite of the upstream's type in the `vendor` package, in that package's order (`vendor.RewriteChat` on `/v1/chat/completions`, `vendor.RewriteMessages` on `/v1/messages`), drops `speed` and `inference_geo` on a vendor hop unless the route row sets the field (`body`), and takes off a field the type says the vendor is not sent (`DroppedFields`: Morph's run tags) (see [The client interface](../vendor/README.md#the-client-interface) and [vendor_quirks.md](../vendor/vendor_quirks.md)). An engine we run gets the body as sent. A rename is logged as a drop of the old name |
| `cachesalt` | on an engine hop, sets the field the engine's type names (`vendor.Engine.CacheKey`: vLLM's and SGLang's `cache_salt`) to the tenant, the caller's own salt prefixed `<team>:` when one was sent; strips it from a vendor hop, whose partition is `cachekey`'s. On with `isolate_caches` |
| `cachekey` | on a vendor hop, sets the vendor's prompt-cache partition to the tenant, in the field its type names (`CacheKey`, `MetadataCacheKey` on `/v1/messages`: `prompt_cache_key` at OpenAI, `user_id` at DeepSeek, `metadata.user_id` on `/v1/messages`), the caller's own value prefixed `<team>:` when one was sent. Anthropic has no such field, Baseten's affinity is a header, an engine of ours is `cachesalt`'s. On with `isolate_caches` |
