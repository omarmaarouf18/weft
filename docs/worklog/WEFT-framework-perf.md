# WEFT-framework-perf: per-response, per-document and per-subscription costs

From the performance audit of `dev` @ 801087a. Branch `claude/framework-perf`. The aim is to fix each
cost in the library, for every service built on it, and not in one service.

## Changed

- `kit/httpx`: new `NewBufferPool`, copy buffers for `httputil.ReverseProxy.BufferPool`. Used by
  `services/gateway` and `ports/saas-gateway`, which allocated 32 KiB for every response.
- `kit/ws`: the hub keeps the connections of each user and of each session. A connect, a suspension and
  a revoked session no longer look at every connection of the instance under the hub's lock.
- `drivers/redis`: a bus subscription waits for messages on a connection of its own, not on one of the
  shared pool.
- `drivers/mongo`: new `All[T]`, which reads a cursor into a slice and reuses its decoding buffers. Used
  by `services/notification`.
- `kit/bus`: the comment of `Concurrency` says what the default gives and costs.

## Measured (4 vCPU, loopback)

| Case | Before | After |
|---|---|---|
| Gateway on one CPU, mTLS upstream, 64 clients, 300-byte responses (3 runs) | 7.9k to 8.6k requests/s, p99 10.9 to 12.1 ms | 11.0k to 11.4k requests/s, p99 9.6 to 9.9 ms |
| Memory allocated per proxied response | 47.0 kB | 14.3 kB |
| `kv.Get` with 10 idle subscriptions and a pool of 10 | p50 2.0 s | p50 0.21 ms |
| The same with 30 subscriptions | p50 5.7 s, 5 of 40 failed | p50 0.20 ms, no errors |
| `services/notification` `List` of 20 | 122.9 kB, 1119 allocations, 0.58 ms | 28.4 kB, 708 allocations, 0.53 ms |
| `Hub.DisconnectUser` with 50,000 connections | looked at all of them | 54 ns, the same as with 1,000 |
| Longest gap in deliveries during a Sentinel failover | 45 ms | 30 ms |

## Decisions

- Redis: one connection per subscription instead of a larger pool. A larger pool only moves the number
  of subscriptions at which the problem appears, and costs every service memory.
- Redis with Sentinel: a copy of the client's options does not follow a failover. It went on reading
  from the old master for 10 s in a test with real servers, until Sentinel had demoted it. The driver
  therefore opens a second Sentinel client for these reads. `NewBus` over a caller's own Sentinel client
  keeps reading through that client's pool, as before.
- `mongo.All` uses the default BSON registry, which is what `mongo.Connect` clients have. A client with a
  registry of its own keeps using `cursor.All`; the comment says so.
- `mongo.All` returns an empty slice, not nil, when nothing matches, so it encodes as `[]`.
- The default bus `Concurrency` stays 1: a higher default would end in-order handling for services that
  rely on it.
- The two new functions are additions (docs/COMPATIBILITY.md); nothing exported changed or went away.

## Verification

- `make check` on the exact tree, with a real MongoDB 7 and a real Redis.
- `TestProxyReusesCopyBuffers` and `TestSubscriptionsDoNotHoldPoolConnections` fail on the old code
  (47126 bytes per response; a GET waited 3.8 s).
- A bus consumer through a planned Sentinel failover between two real Redis servers, 20 s or more of
  publishing, with the old and the new code.

## CHANGELOG text (for the owner to fold in)

- `httpx`: `NewBufferPool` gives `httputil.ReverseProxy` reusable buffers; the gateways use it.
- `drivers/mongo`: `All` reads a cursor into a slice with far less memory than `cursor.All`.
- `drivers/redis`: bus subscriptions no longer use connections of the pool. A service with more
  subscriptions than pool connections (10 per CPU) had every other Redis call wait up to 2 s.
- `ws`: connecting and disconnecting a user costs the same with any number of open connections.
