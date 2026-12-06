package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// tokenBytes is the entropy in every secret Upkeepd issues: session cookies,
// API tokens, invites, password resets, ICS feed URLs, and completion links.
// 256 bits makes guessing irrelevant next to every other attack.
const tokenBytes = 32

// APITokenPrefix marks Upkeepd tokens so secret scanners can recognize one
// that has been pasted into a repository or a chat message.
const APITokenPrefix = "upk_"

var ErrInvalidToken = errors.New("invalid token")

// NewToken returns a URL-safe secret and its lookup hash.
//
// Only the hash is ever stored. A database leak then exposes no usable
// credential, which matters most for completion links and feed URLs, since
// those live in third-party calendars outside anyone's control.
func NewToken() (secret string, hash []byte, err error) {
	raw := make([]byte, tokenBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", nil, fmt.Errorf("generate token: %w", err)
	}
	secret = base64.RawURLEncoding.EncodeToString(raw)
	return secret, HashToken(secret), nil
}

// HashToken returns the storage hash for a secret.
//
// A plain SHA-256 is right here and a password hash would be wrong: the input
// already has 256 bits of entropy, so there is no dictionary to slow down, and
// argon2 on every request would make session lookup the slowest thing in the
// application.
//
// The reverse is not true: never feed a password through this function.
// Low-entropy secrets need HashPassword's salted argon2id, and the separation
// is pinned by TestTokenHashNeverVerifiesAsPassword.
func HashToken(secret string) []byte {
	sum := sha256.Sum256([]byte(secret))
	return sum[:]
}

// EqualTokens compares two token hashes in constant time.
func EqualTokens(a, b []byte) bool {
	return subtle.ConstantTimeCompare(a, b) == 1
}

// NewAPIToken returns a prefixed API token, its lookup prefix, and its hash.
// The lookup prefix is stored in clear so a token can be found in one indexed
// query and listed in the UI without being usable.
func NewAPIToken() (secret, lookup string, hash []byte, err error) {
	raw, _, err := NewToken()
	if err != nil {
		return "", "", nil, err
	}
	secret = APITokenPrefix + raw
	// Long enough to be unique in any realistic instance, short enough to be
	// useless on its own.
	lookup = raw[:12]
	// Hash the token exactly as it will be presented, prefix included.
	// Hashing the unprefixed value instead means no token ever verifies.
	return secret, lookup, HashToken(secret), nil
}

// SplitAPIToken recovers the lookup prefix from a presented token.
func SplitAPIToken(presented string) (lookup string, err error) {
	raw, ok := strings.CutPrefix(presented, APITokenPrefix)
	if !ok || len(raw) < 12 {
		return "", ErrInvalidToken
	}
	return raw[:12], nil
}

// RecoveryCode returns a human-transcribable second-factor backup code.
//
// These get written on paper and typed back months later, so 0/O, 1/I and 1/L
// are all excluded. That leaves 31 characters, which is not a power of two, so
// the bytes are rejection-sampled: taking a modulus of a random byte directly
// would make the first few characters of the alphabet slightly more likely.
func RecoveryCode() (string, []byte, error) {
	const alphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"
	const groups, groupLen = 2, 5

	// The largest multiple of len(alphabet) that fits in a byte. Values at or
	// above it would wrap unevenly, so they are discarded.
	const limit = (256 / len(alphabet)) * len(alphabet)

	out := make([]byte, 0, groups*groupLen+groups-1)
	buf := make([]byte, 1)
	for i := range groups * groupLen {
		if i > 0 && i%groupLen == 0 {
			out = append(out, '-')
		}
		for {
			if _, err := rand.Read(buf); err != nil {
				return "", nil, fmt.Errorf("generate recovery code: %w", err)
			}
			if int(buf[0]) < limit {
				out = append(out, alphabet[int(buf[0])%len(alphabet)])
				break
			}
		}
	}
	code := string(out)
	return code, HashToken(NormalizeRecoveryCode(code)), nil
}

// EmailCode returns a numeric sign-in code.
//
// Digits, because it is read off a phone and typed into the same box as a TOTP
// code, and a mixed alphabet there invites transcription errors. Six of them is
// a million possibilities, which is only safe because the code is single use,
// short lived, and behind a password.
//
// No storage hash is returned with it, unlike the other tokens here: a secret
// this small has to be stored under a password hash rather than a plain
// digest, and a salted hash cannot double as its own lookup key.
func EmailCode() (string, error) {
	const digits = 6

	// The largest multiple of 10 that fits in a byte. Values at or above it
	// would bias the low digits, so they are discarded.
	const limit = 250

	out := make([]byte, 0, digits)
	buf := make([]byte, 1)
	for range digits {
		for {
			if _, err := rand.Read(buf); err != nil {
				return "", fmt.Errorf("generate code: %w", err)
			}
			if int(buf[0]) < limit {
				out = append(out, '0'+buf[0]%10)
				break
			}
		}
	}
	return string(out), nil
}

// NormalizeRecoveryCode makes comparison forgiving of how a code was typed.
func NormalizeRecoveryCode(code string) string {
	return strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(code), "-", ""))
}

// DeriveKey produces a purpose-bound key from the instance secret. Separate
// purposes get separate keys, so a weakness in one use cannot be carried into
// another.
func DeriveKey(instanceSecret []byte, purpose string) []byte {
	mac := hmac.New(sha256.New, instanceSecret)
	mac.Write([]byte("upkeepd/v1/" + purpose))
	return mac.Sum(nil)
}
