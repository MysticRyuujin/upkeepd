package auth

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestPasswordRoundTrip(t *testing.T) {
	hash, err := HashPassword("correct horse battery staple")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if err := VerifyPassword(hash, "correct horse battery staple"); err != nil {
		t.Errorf("VerifyPassword: %v", err)
	}
	if err := VerifyPassword(hash, "wrong"); !errors.Is(err, ErrPasswordMismatch) {
		t.Errorf("wrong password err = %v, want ErrPasswordMismatch", err)
	}
}

func TestPasswordHashesAreSalted(t *testing.T) {
	a, err := HashPassword("same")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	b, err := HashPassword("same")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	// Identical passwords must not produce identical hashes, or a leaked
	// database reveals which users share a password.
	if a == b {
		t.Error("two hashes of the same password are identical; salt is not applied")
	}
}

func TestPasswordHashCarriesItsParameters(t *testing.T) {
	hash, err := HashPassword("x")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	for _, want := range []string{"$argon2id$", "m=", "t=", "p="} {
		if !strings.Contains(hash, want) {
			t.Errorf("hash %q does not contain %q", hash, want)
		}
	}
}

func TestVerifyRejectsMalformedHash(t *testing.T) {
	for name, hash := range map[string]string{
		"empty":          "",
		"not phc":        "plaintext",
		"wrong algo":     "$argon2i$v=19$m=19456,t=2,p=1$c2FsdA$aGFzaA",
		"missing fields": "$argon2id$v=19$m=19456$c2FsdA$aGFzaA",
		"bad base64":     "$argon2id$v=19$m=19456,t=2,p=1$!!!$aGFzaA",
	} {
		t.Run(name, func(t *testing.T) {
			if err := VerifyPassword(hash, "anything"); err == nil {
				t.Error("VerifyPassword accepted a malformed hash")
			}
		})
	}
}

func TestNeedsRehash(t *testing.T) {
	current, err := HashPassword("x")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if NeedsRehash(current) {
		t.Error("a freshly created hash wants rehashing")
	}
	// A hash made with weaker parameters must be upgraded at next login.
	weak := "$argon2id$v=19$m=1024,t=1,p=1$c2FsdHNhbHRzYWx0c2E$aGFzaGhhc2hoYXNoaGFzaGhhc2hoYXNoaGE"
	if !NeedsRehash(weak) {
		t.Error("a weak hash does not want rehashing")
	}
	if !NeedsRehash("garbage") {
		t.Error("an unreadable hash does not want rehashing")
	}
}

func TestTokensAreUniqueAndHashed(t *testing.T) {
	seen := map[string]bool{}
	for range 100 {
		secret, hash, err := NewToken()
		if err != nil {
			t.Fatalf("NewToken: %v", err)
		}
		if seen[secret] {
			t.Fatal("NewToken repeated a value")
		}
		seen[secret] = true

		if !EqualTokens(hash, HashToken(secret)) {
			t.Error("HashToken does not reproduce the stored hash")
		}
		if strings.Contains(string(hash), secret) {
			t.Error("the stored hash contains the secret")
		}
	}
}

func TestAPITokenPrefixAndLookup(t *testing.T) {
	secret, lookup, hash, err := NewAPIToken()
	if err != nil {
		t.Fatalf("NewAPIToken: %v", err)
	}
	if !strings.HasPrefix(secret, APITokenPrefix) {
		t.Errorf("token %q lacks the %q prefix that secret scanners match", secret, APITokenPrefix)
	}

	got, err := SplitAPIToken(secret)
	if err != nil {
		t.Fatalf("SplitAPIToken: %v", err)
	}
	if got != lookup {
		t.Errorf("lookup = %q, want %q", got, lookup)
	}
	// The stored hash must match the token exactly as a client presents it.
	// Hashing the unprefixed value instead means nothing ever authenticates.
	if !EqualTokens(hash, HashToken(secret)) {
		t.Error("the stored hash does not match the presented token")
	}
	// The stored lookup must not be enough to authenticate.
	if EqualTokens(HashToken(lookup), hash) {
		t.Error("the clear-text lookup prefix hashes to the stored secret")
	}

	if _, err := SplitAPIToken("not-an-upkeepd-token"); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("err = %v, want ErrInvalidToken", err)
	}
}

func TestRecoveryCodeIsTranscribable(t *testing.T) {
	code, hash, err := RecoveryCode()
	if err != nil {
		t.Fatalf("RecoveryCode: %v", err)
	}
	// One code cannot prove an alphabet is clean, so sample enough of them
	// that an ambiguous character would have to be very unlucky to hide.
	for range 500 {
		sample, _, err := RecoveryCode()
		if err != nil {
			t.Fatalf("RecoveryCode: %v", err)
		}
		for _, bad := range []string{"0", "O", "1", "I", "L"} {
			if strings.Contains(sample, bad) {
				t.Fatalf("code %q contains ambiguous character %q", sample, bad)
			}
		}
	}
	// Typed back in any reasonable form, it must still match.
	for _, variant := range []string{code, strings.ToLower(code), strings.ReplaceAll(code, "-", ""), " " + code + " "} {
		if !EqualTokens(HashToken(NormalizeRecoveryCode(variant)), hash) {
			t.Errorf("variant %q did not match the stored hash", variant)
		}
	}
}

func TestCipherRoundTrip(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	c, err := NewCipher(secret, "provider-credentials")
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}

	plaintext := []byte("google-refresh-token")
	aad := []byte("account-id-1")

	sealed, err := c.Encrypt(plaintext, aad)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if string(sealed) == string(plaintext) {
		t.Fatal("ciphertext equals plaintext")
	}

	opened, err := c.Decrypt(sealed, aad)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	if string(opened) != string(plaintext) {
		t.Errorf("decrypted %q, want %q", opened, plaintext)
	}
}

func TestCipherRejectsMovedCiphertext(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	c, _ := NewCipher(secret, "provider-credentials")

	sealed, err := c.Encrypt([]byte("token"), []byte("account-1"))
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}

	// Copying one user's encrypted credential into another user's row must
	// not decrypt, or a database write primitive becomes credential theft.
	if _, err := c.Decrypt(sealed, []byte("account-2")); !errors.Is(err, ErrDecrypt) {
		t.Errorf("err = %v, want ErrDecrypt for mismatched associated data", err)
	}
}

func TestCipherRejectsTampering(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	c, _ := NewCipher(secret, "provider-credentials")

	sealed, _ := c.Encrypt([]byte("token"), nil)
	sealed[len(sealed)-1] ^= 0xff

	if _, err := c.Decrypt(sealed, nil); !errors.Is(err, ErrDecrypt) {
		t.Errorf("err = %v, want ErrDecrypt for a tampered ciphertext", err)
	}
}

func TestCipherPurposesAreIsolated(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	a, _ := NewCipher(secret, "provider-credentials")
	b, _ := NewCipher(secret, "totp-seeds")

	sealed, _ := a.Encrypt([]byte("token"), nil)
	// A ciphertext must not cross purposes even under the same instance key.
	if _, err := b.Decrypt(sealed, nil); !errors.Is(err, ErrDecrypt) {
		t.Errorf("err = %v, want ErrDecrypt across purposes", err)
	}
}

func TestDeriveKeyIsStableAndDistinct(t *testing.T) {
	secret := []byte("instance-secret")
	first := DeriveKey(secret, "a")
	if !bytes.Equal(first, DeriveKey(secret, "a")) {
		t.Error("DeriveKey is not deterministic")
	}
	if string(DeriveKey(secret, "a")) == string(DeriveKey(secret, "b")) {
		t.Error("different purposes derive the same key")
	}
	if string(DeriveKey([]byte("other"), "a")) == string(DeriveKey(secret, "a")) {
		t.Error("different instance secrets derive the same key")
	}
}
