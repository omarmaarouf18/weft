Files written by weft v1.0. `golden_test.go` checks that this version still opens them and still
writes the same layout. Never regenerate or edit them: a v1.x release must read everything v1.0
wrote (docs/COMPATIBILITY.md). The keys are obviously fake test keys.

- `legacy_key.txt`: a `DOCUMENT_ENCRYPTION_KEY` without key ids (one bare hex key).
- `keyring.txt`: a keyring, `k2:<hex>,<hex>`: `k2` encrypts, the bare key still reads.
- `11111111-1111-4111-8111-111111111111`: `plaintext.txt` stored with the legacy key (format v1:
  version byte 1, 12-byte nonce, AES-256-GCM ciphertext and tag; the authenticated data is the
  version byte and the object key).
- `22222222-2222-4222-8222-222222222222`: `plaintext.txt` stored with the keyring (format v2:
  version byte 2, key id length, key id, nonce, ciphertext and tag; the authenticated data is
  everything before the nonce and the object key).
