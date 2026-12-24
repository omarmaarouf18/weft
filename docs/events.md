# Events

The events weft's own code publishes and consumes. They are part of the [compatibility
policy](COMPATIBILITY.md) (section 2, events): a consumer written against v1.0 keeps working on every
v1.x. This page is the contract; the tests named in each section fail when code and page drift apart.

Two transports carry events, and they behave differently:

| | Bus (durable) | Pub/sub (live) |
|---|---|---|
| Capability | `bus.Bus` (`s.Bus`, `s.Publish`, `s.Subscribe`) | `pubsub.PubSub` (`s.PubSub`) |
| Delivery | at least once, per consumer group, redelivered after a failure or a crash (not while a handler is still running) | at most once, to whoever is subscribed right now |
| After a restart | a group continues where it stopped | nothing is replayed |
| Used for | facts other services must act on | telling every instance to act now (disconnect a socket) |

## The rules

1. **Payloads change only additively.** A new field may appear in any minor release. A field is never
   removed, renamed, retyped or given a different meaning in v1.x; that needs a new topic or v2.
2. **Every consumer ignores fields it does not know**, and ignores an `action` it does not know. A
   producer can therefore add fields and actions in a minor release without coordinating a rollout.
3. **Producers send every documented field.** A field with no value is the empty string, not missing
   (`users.created` sends `"phone":""`).
4. **Topic and channel names are never reused for another purpose.** Names follow
   `bus.ValidateName`: letters, digits and `. - _ :` only.
5. **Handlers are idempotent.** The bus delivers at least once; use `bus.Message.ID` or the business
   key to deduplicate.

## Bus topics

### `users.created`

| | |
|---|---|
| Producer | `services/auth`, when a one-time-code sign-in creates a user (not on later sign-ins) |
| Consumers | none inside weft. Your services subscribe with their own consumer group |
| Payload | a flat JSON object of strings |
| Delivery | at least once, and it can be late: the sign-in succeeds while the bus is unreachable, and the event is kept with the user and published afterwards (tried again after about a minute) |
| Message key | the user id. A repeated event has a new `bus.Message.ID`, so deduplicate on the key or `user_id` |

| Field | Type | Meaning |
|---|---|---|
| `user_id` | string | the new user's id (a UUID), the `sub` of their tokens |
| `email` | string | lower-cased address; `""` for a phone sign-up |
| `phone` | string | normalised number; `""` for an email sign-up |

Example (committed as `services/auth/testdata/users.created.json`):

```json
{"user_id":"7f9c2d3e-1a4b-4c5d-8e6f-0a1b2c3d4e5f","email":"alice@example.com","phone":""}
```

Tests: `TestUsersCreatedPayload`, `TestUsersCreatedSurvivesABusOutage` and `TestUsersCreatedSurvivesACrash` in
`services/auth`.

### `notifications.send`

| | |
|---|---|
| Producer | any service; the same input as `POST /internal/notifications` |
| Consumer | `services/notification` (group `notification`): validates, stores in the user's inbox, pushes to the user's sockets |
| Payload | a JSON object |
| Delivery | at least once. An invalid payload is dead-lettered at once (`bus.Permanent`); a storage failure is retried up to `MaxDeliveries` (5), then dead-lettered. A redelivered message stays one notification with one id (its live push may repeat). Publishing the event again, or `weft dlq replay`, is a new message |

| Field | Type | Required | Rule |
|---|---|---|---|
| `user_id` | string | yes | the recipient |
| `title` | string | yes | at most 200 characters |
| `body` | string | no | at most 2000 characters |
| `data` | object of strings | no | at most 20 keys |

Example (committed as `services/notification/testdata/notifications.send.json`):

```json
{"user_id":"alice","title":"Welcome","body":"hello","data":{"order":"42"}}
```

Tests: `TestNotificationsSendContract` (the fixture and the fixture plus an unknown field are
delivered), `TestNotificationsSendInvalidIsDeadLettered` and `TestRedeliveredMessageIsStoredOnce` in
`services/notification`.

## Pub/sub channels

### `account:events`

| | |
|---|---|
| Producer | `kit/auth/jwt` (`Manager.RevokeSession`, `Manager.RevokeAllUserTokens`) through `jwt.Options.Events` |
| Consumer | `kit/ws` (`Hub`) on every instance that serves sockets |
| Name | `account:events` by default. `jwt.Options.EventsChannel` and `ws.Options.AccountEvents` rename it; `-` turns it off. The two must match |
| Delivery | at most once. It is a live signal: the revocation itself is in the kv store and is checked on every token verification, so a missed event delays a disconnect, it never keeps a token valid |

Payload: a JSON object with an `action` and the fields that action needs.

| `action` | Fields | Effect |
|---|---|---|
| `ACCOUNT_SUSPENDED` | `user_id` | every socket of that user, on every instance, is closed |
| `SESSION_REVOKED` | `sid` | every socket of that session is closed |

An unknown `action`, a missing field or malformed JSON is ignored.

Examples (committed in `kit/internal/eventfixtures`):

```json
{"action":"ACCOUNT_SUSPENDED","user_id":"alice"}
{"action":"SESSION_REVOKED","sid":"sid-alice"}
```

Tests: `TestRevocationsAreAnnounced` in `kit/auth/jwt` (the producer writes these exact bytes),
`TestAccountEventFixturesDisconnect` and `TestUnrecognisedAccountEventsAreIgnored` in `kit/ws`.

### Room and user broadcasts of `kit/ws`

`Hub.Broadcast` and `Hub.SendToUser` fan messages out to other instances on `<ChannelPrefix><room>`
channels. The envelope between instances is internal to `kit/ws`; its payload is whatever you sent. Do
not publish on these channels yourself.

## Dead letters

A bus message that exhausts its deliveries, or that a handler rejects with `bus.Permanent`, moves to
the topic's dead-letter stream. `Bus.DeadLetters(ctx, topic, n)` reads it (oldest first). With the
Redis driver the stream is `bus:<topic>:dlq`, next to the topic stream `bus:<topic>`; both are capped
at about `MaxLen` entries (default 100000, `redis.BusMaxLen` on the driver) and the prefix is the
driver's `Prefix` option. Trimming drops the oldest entries even if a group has not read them, so a
group that falls further behind than the cap loses messages: see
[Bus retention](OPERATIONS.md#bus-retention). Each dead letter keeps the original message and adds
the original id, the group, the reason and the attempt. `weft dlq list|replay` reads and replays
them ([OPERATIONS.md](OPERATIONS.md#dead-letters)). The stream name is part of the
[Redis key layouts](COMPATIBILITY.md#26-redis-key-layouts-and-other-persisted-data) and does not change in v1.x.

## Not part of this contract

- `orders.created` and `users.deleted` in `examples/orders` are an example's own events.
- Topics you define are yours. Follow the same rules and they stay safe to evolve.
- Message `Headers` carry the trace context (`traceparent`); other header names are reserved.
