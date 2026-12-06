package auth

import (
	"encoding/base64"
	"strings"
	"testing"
)

// Passwords and random tokens live on separate paths: salted argon2id for
// the former, plain SHA-256 for the latter. These tests pin the boundary so
// a future refactor cannot silently store a password under a fast hash.
func TestTokenHashNeverVerifiesAsPassword(t *testing.T) {
	const password = "a-long-enough-password"

	encoded, err := HashPassword(password)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if !strings.HasPrefix(encoded, "$argon2id$") {
		t.Errorf("password hash = %q, want PHC argon2id form", encoded)
	}
	if err := VerifyPassword(encoded, password); err != nil {
		t.Errorf("VerifyPassword(valid) = %v, want nil", err)
	}

	// A token-style SHA-256 digest of the same password must never pass as
	// a credential hash, however it is encoded.
	sum := HashToken(password)
	if len(sum) != 32 {
		t.Errorf("len(HashToken) = %d, want 32", len(sum))
	}
	for name, candidate := range map[string]string{
		"raw":    string(sum),
		"std":    base64.StdEncoding.EncodeToString(sum),
		"rawstd": base64.RawStdEncoding.EncodeToString(sum),
		"url":    base64.RawURLEncoding.EncodeToString(sum),
	} {
		if err := VerifyPassword(candidate, password); err == nil {
			t.Errorf("VerifyPassword(token digest %s) = nil, want an error", name)
		}
	}
}

func TestPasswordHashNeverMatchesTokenCompare(t *testing.T) {
	encoded, err := HashPassword("another-long-enough-password")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	// The token comparison path only ever sees 32-byte SHA-256 digests.
	// A PHC string must not compare equal to one, so a leaked password
	// hash cannot double as a session or API token.
	if EqualTokens([]byte(encoded), HashToken(encoded)) {
		t.Error("password hash compares equal on the token path")
	}
}
