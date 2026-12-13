Redis data written by weft v1.0. `golden_test.go` checks that this version still reads it and still
writes the same layout. Never regenerate or edit this file: a v1.x release must read everything v1.0
wrote (docs/COMPATIBILITY.md).

`layout.json` holds:
- `bus_entry`: a stream entry for topic `orders.created` (stream `bus:<topic>`): fields `d` (data),
  `k` (key), `h` (headers, JSON), `t` (published at, unix milliseconds).
- `dead_letter_entry`: the same message dead-lettered by group `billing` (stream
  `bus:<topic>:dlq`): the original fields plus `id` (original entry id), `g` (group), `r` (reason)
  and `a` (attempt).
- `strings`: plain keys: a rate-limit count (`ratelimit:count:<key>`), a lockout
  (`ratelimit:lockout:<key>`) and a kv value, which the kv store keeps under the key itself.
