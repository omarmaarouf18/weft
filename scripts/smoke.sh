#!/usr/bin/env bash
#
# scripts/smoke.sh <gateway url> — end-to-end check of a running stack from
# deploy/docker-compose.yml with EMAIL_PROVIDER=log (the default there).
#
# Always (plain dev stack, or the mTLS stack below):
#   - sign in with a one-time code through the gateway, /auth/me, create and
#     read an order, read the notification inbox
#   - /internal/ paths are not reachable through the gateway
#   - JWKS: auth publishes its public key, the verifiers (orders, notification)
#     accept a real token and refuse forged ones
#   - refresh tokens rotate, and presenting a used one again revokes the session
#   - a WebSocket opened with a token is closed by the server after logout and
#     the token cannot open a new one (scripts: services/e2e/wsprobe)
#
# With MTLS=1 (stack started with deploy/docker-compose.mtls.yml and the
# certificates of scripts/smoke-certs.sh in $CERTS, default deploy/certs;
# pass the gateway as https://localhost:8080), additionally, on the real
# listeners of auth, notification and orders:
#   - no client certificate, or one from another CA, is refused at the handshake
#   - a valid service certificate that is not the gateway's cannot reach a
#     public route, and the gateway's certificate cannot reach an internal one
#   - the gateway's certificate is how it gets in, and a peer service's
#     certificate reaches the internal routes (the positive controls)
#   - auth's JWKS needs a certificate, and a pushed notification reaches the
#     open WebSocket over the same mTLS hops
#
# Needs bash, curl, jq, docker compose, and Go (to run the WebSocket probe).
set -euo pipefail
GW="${1:-http://localhost:8080}"
API="$GW/api/v1"
MTLS="${MTLS:-}"
CERTS="${CERTS:-deploy/certs}"
COMPOSE=(docker compose -f deploy/docker-compose.yml)
[ -n "$MTLS" ] && COMPOSE+=(-f deploy/docker-compose.mtls.yml)
COMPOSE+=(--env-file deploy/.env)
fail() { echo "SMOKE FAILED: $*"; exit 1; }
step() { echo "smoke: $*"; }
# logged <service> <text>: whether the service's log holds the text. The log
# is read whole before grep sees it: piping docker compose logs into grep -q
# fails under pipefail whenever grep stops reading before the end (SIGPIPE).
logged() {
	local log
	log="$("${COMPOSE[@]}" logs --no-color "$1" 2>/dev/null)" || return 1
	grep -qF -- "$2" <<<"$log"
}

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

# gw curls the gateway (trusting the test CA when it serves TLS).
gw_tls=()
[ -n "$MTLS" ] && gw_tls=(--cacert "$CERTS/ca.crt")
gw() { curl -sS --max-time 15 ${gw_tls[@]+"${gw_tls[@]}"} "$@"; }
# code prints only the HTTP status of a request to the gateway.
code() { gw -o /dev/null -w '%{http_code}' "$@" || true; }
expect() { # expect <what> <want> <got>
	[ "$2" = "$3" ] || fail "$1: want $2, got $3"
	echo "  ok: $1 -> $3"
}

# signin <label> signs a new user in; sets $email, $tokens, $access, $refresh.
signin() {
	email="smoke-$1-$(date +%s)@example.com"
	gw -f -X POST "$API/auth/otp/request" -H 'Content-Type: application/json' \
		-d "{\"channel\":\"email\",\"destination\":\"$email\"}" >/dev/null || fail "otp request ($1)"
	local otp=""
	for _ in $(seq 1 20); do
		otp="$("${COMPOSE[@]}" logs --no-color auth 2>/dev/null | grep "$email" | grep -oE 'code_dev_only[=:" ]+[0-9]{6}' | grep -oE '[0-9]{6}' | tail -1 || true)"
		[ -n "$otp" ] && break
		sleep 0.5
	done
	[ -n "$otp" ] || fail "no code in the auth log ($1)"
	tokens="$(gw -f -X POST "$API/auth/otp/verify" -H 'Content-Type: application/json' \
		-d "{\"channel\":\"email\",\"destination\":\"$email\",\"code\":\"$otp\"}")" || fail "otp verify ($1)"
	access="$(printf '%s' "$tokens" | jq -r .access_token)"
	refresh="$(printf '%s' "$tokens" | jq -r .refresh_token)"
	[ -n "$access" ] && [ "$access" != null ] || fail "no access token ($1)"
	[ -n "$refresh" ] && [ "$refresh" != null ] || fail "no refresh token ($1)"
}
bearer() { printf 'Authorization: Bearer %s' "$1"; }

# b64url_json decodes one base64url segment of a token to JSON; b64url encodes stdin.
b64url_json() { printf '%s' "$1" | jq -R 'gsub("-";"+") | gsub("_";"/") | @base64d | fromjson'; }
b64url() { openssl base64 -A | tr '+/' '-_' | tr -d '='; }

# --- sign-in, orders, inbox --------------------------------------------------
step "sign in through the gateway"
signin main
auth=(-H "$(bearer "$access")")

me="$(gw -f "$API/auth/me" "${auth[@]}")" || fail "/auth/me"
[ "$(printf '%s' "$me" | jq -r .email)" = "$email" ] || fail "/auth/me returned $me"

order="$(gw -f -X POST "$API/orders" "${auth[@]}" -H 'Content-Type: application/json' -d '{"item":"smoke"}')" || fail "create order"
order_id="$(printf '%s' "$order" | jq -r .id)"
gw -f "$API/orders/$order_id" "${auth[@]}" >/dev/null || fail "read order"

inbox="$(gw -f "$API/notifications" "${auth[@]}")" || fail "notification inbox"
[ "$(printf '%s' "$inbox" | jq -r '.items | type')" = array ] || fail "notification inbox returned $inbox"
expect "inbox without a token" 401 "$(code "$API/notifications")"

expect "internal path through the gateway" 404 "$(code "$API/orders/internal/x")"

# --- JWKS: the verifiers trust auth's published key, and only that --------------
step "JWKS and token verification"
kid="$(b64url_json "${access%%.*}" | jq -r .kid)"
[ -n "$kid" ] && [ "$kid" != null ] || fail "the access token has no kid"
jwks="$(gw -f "$API/auth/.well-known/jwks.json")" || fail "public JWKS"
printf '%s' "$jwks" | jq -e --arg kid "$kid" '.keys | map(.kid) | index($kid) != null' >/dev/null ||
	fail "the JWKS does not hold the signing key $kid: $jwks"
# orders and notification verify with keys they fetched from auth (JWT_JWKS_URL);
# a token from auth passes there, and these do not:
header="${access%%.*}"
payload="$(printf '%s' "$access" | cut -d. -f2)"
real_sig="${access##*.}"
random_sig="$(head -c 64 /dev/urandom | b64url)"
admin_payload="$(b64url_json "$payload" | jq -c '.role="admin"' | b64url)"
for variant in "random signature:$header.$payload.$random_sig" "edited claims:$header.$admin_payload.$real_sig" "no signature:$header.$payload."; do
	name="${variant%%:*}"
	forged="${variant#*:}"
	expect "orders, token with $name" 401 "$(code "$API/orders/$order_id" -H "$(bearer "$forged")")"
	expect "notification, token with $name" 401 "$(code "$API/notifications" -H "$(bearer "$forged")")"
done

# --- refresh-token rotation and reuse detection --------------------------------
step "refresh token reuse revokes the session"
signin reuse
first_access="$access"
first_refresh="$refresh"
rotated="$(gw -f -X POST "$API/auth/refresh" -H 'Content-Type: application/json' -d "{\"refresh_token\":\"$first_refresh\"}")" || fail "refresh"
second_access="$(printf '%s' "$rotated" | jq -r .access_token)"
second_refresh="$(printf '%s' "$rotated" | jq -r .refresh_token)"
[ -n "$second_refresh" ] && [ "$second_refresh" != null ] && [ "$second_refresh" != "$first_refresh" ] || fail "the refresh token did not rotate"
expect "/auth/me with the refreshed token" 200 "$(code "$API/auth/me" -H "$(bearer "$second_access")")"
# The first token is spent. Presenting it again means two parties hold it.
expect "a used refresh token" 401 "$(code -X POST "$API/auth/refresh" -H 'Content-Type: application/json' -d "{\"refresh_token\":\"$first_refresh\"}")"
expect "/auth/me after reuse (token from the refresh)" 401 "$(code "$API/auth/me" -H "$(bearer "$second_access")")"
expect "/auth/me after reuse (token from sign-in)" 401 "$(code "$API/auth/me" -H "$(bearer "$first_access")")"
expect "the rotated refresh token after reuse" 401 "$(code -X POST "$API/auth/refresh" -H 'Content-Type: application/json' -d "{\"refresh_token\":\"$second_refresh\"}")"
logged auth refresh_token_reuse || fail "auth did not log refresh_token_reuse"
# Only the reused session died; the main user's session is untouched.
expect "/auth/me of an unrelated session" 200 "$(code "$API/auth/me" "${auth[@]}")"

# --- WebSocket closes on logout ------------------------------------------------
step "a WebSocket closes after logout"
command -v go >/dev/null || fail "go is required to build the WebSocket probe (see the header)"
go build -o "$work/wsprobe" ./services/e2e/wsprobe || fail "build the WebSocket probe"
signin socket
probe=("$work/wsprobe" -api "$API" -token "$access")
if [ -n "$MTLS" ]; then
	# Also push a notification to the open socket through the internal route,
	# with a peer service's certificate: the socket is live, not just open.
	socket_user="$(gw -f "$API/auth/me" -H "$(bearer "$access")" | jq -r .id)"
	probe+=(-ca "$CERTS/ca.crt" -user "$socket_user" -notify-url https://localhost:18082/internal/notifications
		-cert "$CERTS/caller.crt" -key "$CERTS/caller.key")
fi
"${probe[@]}" || fail "WebSocket probe"

# --- mTLS between the services -------------------------------------------------
if [ -n "$MTLS" ]; then
	step "mTLS on auth, notification and orders"
	for f in ca.crt caller.crt caller.key gateway.crt gateway.key rogue.crt rogue.key; do
		[ -r "$CERTS/$f" ] || fail "missing $CERTS/$f (run scripts/smoke-certs.sh)"
	done
	# peer <cert name|none|rogue> <curl args>: the status of a request to a
	# service's own port, or 000 when the TLS handshake was refused.
	peer() {
		local who="$1"
		shift
		local id=()
		case "$who" in
		none) ;;
		*) id=(--cert "$CERTS/$who.crt" --key "$CERTS/$who.key") ;;
		esac
		curl -s -o /dev/null -w '%{http_code}' --max-time 10 --cacert "$CERTS/ca.crt" ${id[@]+"${id[@]}"} "$@" || true
	}
	# A fresh session: the socket step logged its own out.
	signin peers
	tok=(-H "$(bearer "$access")")
	new_order="$(gw -f -X POST "$API/orders" "${tok[@]}" -H 'Content-Type: application/json' -d '{"item":"mtls"}')" || fail "create order (peers)"
	peers_order="$(printf '%s' "$new_order" | jq -r .id)"

	# Each service says so itself: the listener it started is mutual TLS.
	for svc in auth notification orders; do
		logged "$svc" 'transport=mtls' || fail "$svc did not start an mTLS listener"
		echo "  ok: $svc serves mTLS"
	done
	# service: base URL, a public route, an internal route and the status a
	# peer service reaches it with (the handler answers; auth is not in the way).
	check_service() { # check_service <name> <base> <public path> <internal method> <internal path> <internal body> <peer status>
		local name="$1" base="$2" pub="$3" imethod="$4" ipath="$5" ibody="$6" want="$7"
		expect "$name: no client certificate" 000 "$(peer none "$base$pub")"
		expect "$name: certificate from another CA" 000 "$(peer rogue "$base$pub")"
		expect "$name: plain HTTP on the TLS port" 400 "$(curl -s -o /dev/null -w '%{http_code}' --max-time 10 "http://${base#https://}$pub" || true)"
		expect "$name: a peer's certificate on a public route" 401 "$(peer caller "$base$pub" "${tok[@]}")"
		expect "$name: the gateway's certificate on a public route" 200 "$(peer gateway "$base$pub" "${tok[@]}")"
		expect "$name: the gateway's certificate on an internal route" 403 "$(peer gateway -X "$imethod" "$base$ipath" -H 'Content-Type: application/json' -d "$ibody")"
		expect "$name: no certificate on an internal route" 000 "$(peer none -X "$imethod" "$base$ipath" -H 'Content-Type: application/json' -d "$ibody")"
		expect "$name: a peer's certificate on an internal route" "$want" "$(peer caller -X "$imethod" "$base$ipath" -H 'Content-Type: application/json' -d "$ibody")"
	}
	check_service auth https://localhost:18081 /auth/me GET /internal/jwks '' 200
	check_service notification https://localhost:18082 /notifications POST /internal/notifications '{}' 400
	check_service orders https://localhost:18083 "/orders/$peers_order" GET /internal/orders/none '' 404

	# INTERNAL_CALLERS names caller only: another service of the same CA is
	# refused where roles change, sessions end and notifications are sent.
	expect "auth: a listed service reads a user" 404 "$(peer caller https://localhost:18081/internal/users/none)"
	expect "auth: a service that is not listed" 403 "$(peer orders -X POST https://localhost:18081/internal/users/none/role -H 'Content-Type: application/json' -d '{"role":"admin"}')"
	expect "notification: a service that is not listed" 403 "$(peer orders -X POST https://localhost:18082/internal/notifications -H 'Content-Type: application/json' -d '{}')"

	# JWKS over the mTLS hop: not without a certificate, and the key is the
	# one that signed our token.
	expect "JWKS without a certificate" 000 "$(peer none https://localhost:18081/internal/jwks)"
	peer_jwks="$(curl -sS --max-time 10 --cacert "$CERTS/ca.crt" --cert "$CERTS/caller.crt" --key "$CERTS/caller.key" https://localhost:18081/internal/jwks)" || fail "JWKS with a peer certificate"
	printf '%s' "$peer_jwks" | jq -e --arg kid "$kid" '.keys | map(.kid) | index($kid) != null' >/dev/null ||
		fail "auth's internal JWKS does not hold $kid: $peer_jwks"
fi

echo "SMOKE PASSED"
