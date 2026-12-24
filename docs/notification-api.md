# Notification service API

The contract of `services/notification` for clients and for other services. It is part of the
[compatibility policy](COMPATIBILITY.md) (section 2.3): a v1.x release does not remove or rename a
route, a field, a status code or an error code on this page or in
[openapi.yaml](../services/notification/openapi.yaml), and does not start requiring what was
optional. It may add routes, optional request fields and response fields, so a client ignores
fields it does not know.

`openapi.yaml` describes the HTTP routes. This page adds the WebSocket frames and the rules around
them. `services/notification/contract_test.go` and `frames_test.go` run every route, status code and
frame below against the real handlers and fail when this page, the spec and the code differ.

## Who can call what

| Route | Caller | Credential |
|---|---|---|
| `GET /notifications`, `POST /notifications/{id}/read`, `POST /notifications/read-all`, `GET /notifications/ws` | an end user, through the gateway | access token: `Authorization: Bearer <token>` (the WebSocket route also accepts `?token=<token>`, for browsers that cannot set headers) |
| `POST /internal/notifications` | a service named in `INTERNAL_CALLERS` (default: none) | the caller's certificate (ADR 0007). Not reachable through the gateway |
| topic `notifications.send` | any service that can publish on the bus | see [events.md](events.md) |

A notification belongs to the user it was sent to. A user reads and marks only their own; another
user's id answers `404`, not `403`.

## Errors

Client-visible errors are `{"error": string, "code": string, "request_id": string}`. The codes this
service produces:

| Status | `code` | When |
|---|---|---|
| 401 | `unauthorized` | no token (or, on the internal route, no certificate) |
| 401 | `invalid_token` | the token is malformed, expired or revoked |
| 403 | `forbidden` | the caller's certificate is not allowed on the internal route |
| 500 | `internal_error` | an unexpected failure; the cause is logged, never returned |
| 503 | `service_unavailable` | the token revocation store cannot be reached; retry |

Two answers are shorter, `{"error": string}` only: `404` `"not found"` on
`POST /notifications/{id}/read`, and `400` on `POST /internal/notifications` (`"invalid JSON body"`,
or the field rule that failed). Clients branch on the status, and on `code` where there is one.

## Notification

```json
{"id":"…","title":"Welcome","body":"hello","data":{"order":"42"},"read":false,"created_at":"2026-12-13T09:30:00Z"}
```

| Field | Type | Notes |
|---|---|---|
| `id` | string | opaque; sorts by creation time; use it as the `before` cursor |
| `title` | string | always present |
| `body` | string | omitted when empty |
| `data` | object of strings | omitted when empty |
| `read` | boolean | `false` when created |
| `created_at` | string | UTC, RFC 3339 |

The recipient id is never part of the response.

## Pagination

`GET /notifications?limit=<n>&before=<id>` returns the newest first. `limit` is 1 to 100; a missing,
non-numeric, zero, negative or larger value gives 20. `before` is the `id` of the oldest item the client
already has; the page holds items older than it. An unknown `before` gives an empty page. The response
always has `items` (`[]` when empty, never `null`) and `unread`, the user's total unread count.

## WebSocket: `GET /notifications/ws`

The client opens the socket with a normal WebSocket handshake and credentials as above. The upgrade is
refused with `401` before it happens when the token is missing or invalid, and with `403` when the
request carries an `Origin` header that is not listed in `WS_ORIGINS` (a request with no `Origin`
header, such as a native app or a server, is allowed).

**Server to client.** One frame type, a **text** frame holding JSON:

```json
{"type":"notification","item":{"id":"…","title":"Welcome","read":false,"created_at":"2026-12-13T09:30:00Z"}}
```

`item` is a Notification as above. It is pushed to every open socket of the recipient (on every
instance) once the notification is stored. A client that connects later gets nothing for the past:
it lists with `GET /notifications`. A push can be lost (a closed socket, a full send buffer), a stored
notification cannot, so a client lists again after it reconnects. A push can also repeat, with the same
`id`: a client replaces the item it has. New `type` values may appear in a
minor release; a client ignores a `type` it does not know.

**Client to server.** Nothing: the socket is push-only and every message the client sends is ignored
(it does not mark anything read; use the POST routes). A frame over 64 KiB closes the connection.

**Closing.**
- The server closes the socket when the user's account is suspended, all their tokens are revoked,
  or their session is revoked or logged out (the `account:events` channel, see
  [events.md](events.md)). The client must not reconnect with the same token.
- A user has at most 10 open sockets per service instance; opening an 11th closes the oldest.
- The server sends a ping about every 54 seconds and expects a pong within 60; a connection that does
  not answer is closed. Clients that use a standard WebSocket library answer pings automatically.

## `POST /internal/notifications` and `notifications.send`

Both take the same JSON object and have the same rules; the topic is the durable form (it is
redelivered on failure) and the route is the synchronous one (it returns the stored notification).

| Field | Type | Required | Rule |
|---|---|---|---|
| `user_id` | string | yes | the recipient |
| `title` | string | yes | at most 200 characters |
| `body` | string | no | at most 2000 characters |
| `data` | object of strings | no | at most 20 keys |

The route answers `201` with the stored Notification. Unknown request fields are ignored.
