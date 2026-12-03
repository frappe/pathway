# transport/respond: status vocabulary

## Purpose

`respond` writes every refusal that pathway sends to a client. Each refusal uses the error shape of the surface that the request came in on. Thus a client parses a refusal the same way, whichever stage refused the request. `respond` does not decide when to refuse. The middleware stages and the handlers decide that.

A surface is the base path that a client uses: `/openai` or `/anthropic`.

## Error shape

| Client | Shape |
|---|---|
| OpenAI clients | `{"error":{"message":…,"type":…}}` |
| Under `/anthropic` | `{"type":"error","error":{…}}` |
| Under `/openai` | `{"error":{…}}` |

`type` is the class of the error. pathway names it from the status, as the Anthropic API names it (`authentication_error`, `rate_limit_error`, …). The exceptions are `maintenance` and `draining`, because a 503 alone does not say which of the two applies.

## Status codes

| Status | Meaning | When pathway returns it | Client action |
|---|---|---|---|
| 400 | The request is not valid. | The body is not a JSON object, names no `model`, or its `fallbacks` is not a list of at most 3 names. Also a bad `X-Grove-Metadata` header, or a tool that the route denies. | Correct the request. |
| 401 | The credential is not valid. | There is no key, the key is unknown, or the key is revoked. | Correct the credential. |
| 402 | The cap is spent. | The cap of the key is spent, or the team of the key is limited. See [Message of a 402](#message-of-a-402). | Get a higher cap. A retry does not help. |
| 403 | The key has no access. | The key exists but cannot use this model, or the key is restricted to a different geography. | Ask for access. |
| 404 | The path or the model does not serve this. | The base has no such path, or the model does not serve the path or the input. | Use the path that the message names. |
| 405 | The method is not allowed. | A model list path got a method other than `GET`. | Use `GET`. |
| 408 | The body is late. | The body did not arrive within 60 seconds of the headers. | Send the request again on a connection that works. |
| 413 | The body is too large. | The body is larger than `max_body_bytes`. | Send less. |
| 429 | Capacity or a rate limit is reached. | Every replica is at capacity, or the key is over a rate limit. | Back off and retry. See [Retry headers of a 429](#retry-headers-of-a-429). |
| 499 | The client left. | The client left before the upstream answered, or its exit cancelled a store read. See [Status 499](#status-499). | None. |
| 500 | pathway failed. | A stage panicked, or a rewrite of the body failed. The message is `gateway error`. | Retry. |
| 502 | The upstream failed. | pathway could not reach the upstream, or the request from pathway to the upstream failed. | Retry. A different replica can take the request. |
| 503 | pathway cannot serve now. | The model has no healthy placement, a store is unreadable, or pathway is in a connection drain or in maintenance. | Retry with backoff. `Retry-After` is set for a connection drain and for maintenance. |
| 504 | The upstream timed out. | The upstream sent no headers within `upstream_read_timeout`, or pathway could not dial it in time. | Retry. A different replica can take the request. |

### Message of a 402

Grove can push a `cap_message` for the team of the key. If the cap of the key is spent and the team has a `cap_message`, the message of the 402 is that text.

### Retry headers of a 429

For a rate limit, pathway sets `Retry-After`. If the limit resets more than 1 minute later, pathway also sets `X-Should-Retry: false`. An SDK then raises an error and does not sleep for an hour, a day or a month.

### Status 499

A 499 is only in the access line. No client is there to receive it.
