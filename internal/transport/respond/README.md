# transport/respond: status vocabulary

## Purpose

`respond` writes the refusals that pathway sends to a client. A refusal uses the error shape of the surface that the request came in on. Thus a client parses a refusal the same way, whichever stage refused the request. `respond` does not decide when to refuse. The middleware stages and the handlers decide that.

A surface is the base path that a client uses: `/openai` or `/anthropic`.

`respond` also writes the JSON answers of the handlers (`JSON` and `Status`). Each answer has `Content-Type: application/json`.

## Error shape

| Surface | Shape |
|---|---|
| `/openai`, and every path outside the two surfaces | `{"error":{"message":…,"type":…}}` |
| `/anthropic` | `{"type":"error","error":{"type":…,"message":…}}` |

These rules select the shape:

- A request is on the Anthropic surface if its path starts with `/anthropic/`, or if the server marked the request with the Anthropic dialect. The server sets that mark before it removes the base from the path.
- `ErrorFor`, `TypedErrorFor` and `DenialFor` get the request and select the shape of its surface.
- `Error`, `TypedError` and `Denial` get no request. They always write the OpenAI shape.

These refusals have the OpenAI shape on every surface, because their callers use the second group of functions:

- The 500 of a panic (`recover`) and the 500 of a request for which the chain selected no route
- The 404 of a path at the root
- The 503 of `/healthz`
- The JSON errors of the admin endpoints

### Error type

`type` is the class of the error. pathway names it from the status, as the Anthropic API names it. The two shapes carry the same `type`.

| Status | `type` |
|---|---|
| 400 | `invalid_request_error` |
| 401 | `authentication_error` |
| 402 | `billing_error` |
| 403 | `permission_error` |
| 404 | `not_found_error` |
| 413 | `request_too_large` |
| 429 | `rate_limit_error` |
| 503, 529 | `overloaded_error` |
| Any other status | `api_error` |

The exceptions are:

- The 503 of a connection drain has the type `draining`, and the 503 of maintenance has the type `maintenance`. A 503 alone does not say which of the two applies.
- The 405 of a model list has the type `invalid_request_error`.
- A refusal of an ingress has the type `grove_ingress`. See [`pick`](../http/middleware/README.md#pick).

### Refusals that do not use the error functions

- An error that an upstream sends. pathway relays the status and the body as the upstream sent them. The exception is an answer that [`retry`](../http/middleware/README.md#retry) replaces with a 502.
- The 502 and the 504 of a hop that got no answer, and the error event at the end of a broken stream. `proxy` writes them in the same two shapes, with the type `api_error`. See [proxy](../http/proxy/README.md#failure-behavior).
- The refusals of an ingress. They have the OpenAI shape and the header `X-Grove-Reason`.
- The plain text refusals of the admin endpoints: the 403 `forbidden` and the 400 of a bad body.

## Status codes

The table shows the statuses that pathway itself returns on the data path of a gateway. For the exact message of each refusal, see the stage in [middleware](../http/middleware/README.md).

| Status | Meaning | When pathway returns it | Client action |
|---|---|---|---|
| 400 | The request is not valid. | pathway cannot read the body, the body is not a JSON object, or it names no `model`. Also a bad `fallbacks` field, a bad `X-Grove-Metadata` header, or a tool that the routes deny. | Correct the request. |
| 401 | The credential is not valid. | There is no key, the store does not have the key, or the status of the key is not `active`. | Correct the credential. |
| 402 | The cap is spent. | The cap of the key is spent, or the team of the key is limited. See [Message of a 402](#message-of-a-402). | Get a higher cap. A retry does not help. |
| 403 | The key has no access. | No group and no allow list of the key grants this model, or the key is restricted to a different geography. | Ask for access. |
| 404 | The path or the model does not serve this. | The base has no such path, or no route of the model serves the path or takes the input. | Use the path that the message names. |
| 405 | The method is not allowed. | A model list path got a method other than `GET`. | Use `GET`. |
| 408 | The body is late. | pathway did not get the part of the body that it reads within 60 seconds. | Send the request again on a connection that works. |
| 413 | The body is too large. | The body is larger than `max_body_bytes`. | Send less. |
| 429 | Capacity or a rate limit is reached. | Every replica of the model is at capacity, or the key or its team is over a rate limit. | Back off and retry. See [Retry headers of a 429](#retry-headers-of-a-429). |
| 499 | The client left. | The client left before the upstream answered, or its exit cancelled a store read. See [Status 499](#status-499). | None. |
| 500 | pathway failed. | A stage panicked, a rewrite of the body failed, or the chain selected no route. The message is `gateway error`. | Retry. |
| 502 | The upstream failed. | pathway could not connect to the upstream, or the connection broke before the answer. Also when the upstream refused the credential or the account of pathway. | Retry. A different replica can take the request. |
| 503 | pathway cannot serve now. | The model has no healthy route or no route with pricing, a store is unreadable, or pathway is in a connection drain or in maintenance. | Retry with backoff. See [Retry header of a 503](#retry-header-of-a-503). |
| 504 | The upstream timed out. | The upstream sent no headers within `upstream_read_timeout`, or pathway could not dial it within 10 seconds. | Retry. A different replica can take the request. |

Notes on the table:

- The 403 for a model does not say if the model exists. A model name that pathway does not know gets the same 403.
- A `fallbacks` field is bad if it is not a list of model names, has more than 3 names, or has an empty name.
- The 60 seconds of the 408 start when the `body` stage starts. For a multipart form, pathway reads only as far as the `model` field.
- The checks have an order. `quota` runs before `modelaccess`, so a key that is not `active` and has no credit gets the 402. See [The chain](../http/middleware/README.md#the-chain).
- pathway can try a different credential or a fallback model before it returns a 429, 502, 503 or 504. See [`fallback`](../http/middleware/README.md#fallback).

### Message of a 402

The message of a 402 is `key credits exhausted`, with one exception. Grove can push a `cap_message` on the record of a team. If the cap of the key is spent, the team has a `cap_message`, and the team is not limited, the message is that text.

### Retry headers of a 429

- For a rate limit, pathway sets `Retry-After` to the seconds until the limit resets. If more than one limit is reached, pathway uses the limit that resets last.
- If that value is more than 60, pathway also sets `X-Should-Retry: false`. The header tells an SDK not to retry by itself. Without it, an SDK can sleep for an hour, a day or a month.
- The 429 for capacity has neither header.

### Retry header of a 503

| Cause of the 503 | `Retry-After` | `Connection` |
|---|---|---|
| Connection drain | `5` | `close` |
| Maintenance | `30` | `close` |
| Any other cause | Not set | Not set |

The 503 of `/healthz` has neither header. A 503 or a 429 that pathway relays from an upstream keeps the `Retry-After` of the upstream.

### Status 499

A 499 is only in the access line. No client is there to receive it. The access line has `failure_class=cancelled` for it.
