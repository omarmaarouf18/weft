#!/usr/bin/env bash
#
# scripts/smoke-certs.sh [dir] — throwaway certificates for the mTLS smoke
# test (deploy/docker-compose.mtls.yml). Default dir: deploy/certs.
#
# Writes, all under dir:
#   ca.crt                    the internal CA the services trust (its key is deleted)
#   <service>.crt/.key        one per service (gateway, auth, notification,
#                             orders); the first DNS SAN is the service name,
#                             which is how peers identify each other (ADR 0007)
#   caller.crt/.key           a valid service identity ("caller") the smoke
#                             test uses from the host, as a peer service would
#   rogue-ca.crt              a CA nobody trusts
#   rogue.crt/.key            "orders" signed by that rogue CA
#
# These keys are for the test stack only: they are world-readable so the
# non-root container user can read the bind mount, they live for two days,
# and deploy/certs is git-ignored. Never use them anywhere else.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DIR="${1:-$ROOT/deploy/certs}"
command -v openssl >/dev/null || { echo "smoke-certs: openssl is required" >&2; exit 1; }

rm -rf "$DIR"
mkdir -p "$DIR"
cd "$DIR"

newca() { # newca <name> <common name>
	openssl ecparam -name prime256v1 -genkey -noout -out "$1.key" 2>/dev/null
	openssl req -x509 -new -key "$1.key" -sha256 -days 2 -subj "/CN=$2" \
		-addext "basicConstraints=critical,CA:TRUE" -addext "keyUsage=critical,keyCertSign,cRLSign" \
		-out "$1.crt"
}

# leaf <ca name> <file name> <service name>: client and server certificate
# whose first DNS SAN is the service name (plus localhost for host-side calls).
leaf() {
	local ca="$1" file="$2" name="$3"
	openssl ecparam -name prime256v1 -genkey -noout -out "$file.key" 2>/dev/null
	openssl req -new -key "$file.key" -subj "/CN=$name" -out "$file.csr"
	printf 'basicConstraints=CA:FALSE\nkeyUsage=digitalSignature\nextendedKeyUsage=serverAuth,clientAuth\nsubjectAltName=DNS:%s,DNS:localhost\n' "$name" >"$file.ext"
	openssl x509 -req -in "$file.csr" -CA "$ca.crt" -CAkey "$ca.key" -CAcreateserial \
		-days 2 -sha256 -extfile "$file.ext" -out "$file.crt" 2>/dev/null
	rm -f "$file.csr" "$file.ext"
}

newca ca "weft smoke CA"
for svc in gateway auth notification orders; do
	leaf ca "$svc" "$svc"
done
leaf ca caller caller

newca rogue-ca "weft smoke rogue CA"
leaf rogue-ca rogue orders

rm -f ./*.srl ca.key rogue-ca.key # nothing signs after this point
chmod 644 ./*.crt ./*.key
echo "smoke-certs: wrote $(ls | wc -l) files to $DIR"
