# Credential Vault Module

AES-256-GCM envelope encryption and key-rotation keyring for managed query target credentials.

## Files
| File | Responsibility |
|------|---------------|
| keyring.go | `Keyring` (`cv1.<keyId>.<base64url>` AES-256-GCM envelope with AAD binding `"cv1:" + keyId + ":" + credentialRef`), explicit primary/legacy key ring construction, and zero-config domain-separated `JWT_SECRET` fallback (`derived-v1`) |
| keyring_test.go | Unit tests covering round-trip encryption, nonce uniqueness, cross-ref AAD tamper rejection, key rotation decryption via legacy keys, and wrong-key/malformed-envelope failure without plaintext leakage |

## Exports
- `NewKeyring(primaryKeyID, primaryKey, legacyKeys)` — builds an AES-256-GCM keyring from explicit 32-byte keys
- `NewDerivedKeyring(jwtSecret, legacyKeys)` — derives a deterministic 32-byte key under key ID `derived-v1`
- `ValidateKeyID(keyID)` — enforces `^[a-zA-Z0-9_-]{1,64}$`
- `(*Keyring).Encrypt(credentialRef, plaintext)` / `(*Keyring).Decrypt(credentialRef, ciphertext)` / `(*Keyring).PrimaryKeyID()`

## Dependencies
- Upstream: Go standard library (`crypto/aes`, `crypto/cipher`, `crypto/rand`, `crypto/sha256`, `encoding/base64`)
- Downstream: `internal/service`, `internal/serverboot`
