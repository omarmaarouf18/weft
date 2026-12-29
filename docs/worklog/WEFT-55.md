# WEFT-55: Use and document kit/httpx pagination helpers

## Changed
- `examples/orders/main.go`: added `GET /orders` behind `auth.RequireUser`, using `httpx.PageFrom(r, 20, 100)` and `httpx.WritePage`, backed by a tenant- and user-scoped `store.list` method implemented in both `mongoStore` (`$eq` filter, `created_at`/`_id` descending sort, skip/limit, count with the same filter, compound index comment) and `memStore` (same ordering and empty-slice-past-end semantics). Errors are returned through `httpx.WriteSafeError`.
- `examples/orders/main_test.go`: added `TestListOrders` covering unauthorized access, default page/limit and newest-first order, pagination with `has_next` true then false, empty page past the end encoded as `[]`, `limit` above 100 falling back to 20, and user/tenant isolation for both items and total counts.
- `docs/getting-started.md`: added a pagination snippet in section "4. Use the building blocks" showing `httpx.PageFrom` and `httpx.WritePage`, the JSON response fields, and the fallback behaviour for invalid/out-of-range `page` and `limit`.

## Decisions
- Used `store.list(ctx context.Context, t tenantID, userID string, p httpx.Page) ([]Order, int64, error)` with `t tenantID` first after `ctx` to match the tenant-isolation pattern documented in `examples/orders/main.go` and `docs/SECURITY.md`.
- Sorted by `{created_at: -1, _id: -1}` in `mongoStore` and `CreatedAt` descending then `ID` descending in `memStore`, matching `services/notification/store.go` and giving a total order; used `mongo.All[Order]` from `drivers/mongo` to decode and close the cursor with a non-nil empty slice.
- Documented the needed MongoDB compound index `{tenant_id: 1, user_id: 1, created_at: -1, _id: -1}` in a comment at `mongoStore.list` without adding index creation, because `examples/orders/main.go` does not create indexes.
- Checked `README.md` and `docs/` for route lists of `examples/orders`; none exists (`README.md` links to `examples/orders/main.go` and has only a minimal illustrative snippet in "A service"; `docs/SECURITY.md` mentions `get`/`insert` store methods for tenant isolation but has no route list).

## Questions for the owner
- For CHANGELOG: Added `GET /orders` paginated listing in `examples/orders` using `httpx.PageFrom` and `httpx.WritePage`, and documented pagination in `docs/getting-started.md`. (work stopped here? no)
- `docs/SECURITY.md` ("Tenant isolation") mentions `get(ctx, tenant, id)` and `insert(ctx, tenant, order)` as examples of the store pattern; it was left untouched as outside the allowed paths and not a route list. (work stopped here? no)

## Verification (literal output)
`make check` passes (it is what lets this be committed). `TestListOrders` fails when the user filter is removed
from the store. `mongoStore.list` was compared with `memStore.list` in a scratch test on a real MongoDB 7: 21
orders with equal timestamps, the same order ids on all three pages, an empty non-nil slice past the end.

## Not verified
- The repository has no test of `mongoStore` in `examples/orders`; the comparison above was run once by hand.
