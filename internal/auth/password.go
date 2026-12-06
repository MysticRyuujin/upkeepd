// Package auth implements credentials, sessions, and second factors.
package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"runtime"
	"strings"

	"golang.org/x/crypto/argon2"
)

// Argon2 parameters. These follow the OWASP second recommended option:
// 19 MiB of memory, two iterations. Memory is the expensive dimension for an
// attacker with GPUs, and 19 MiB stays comfortable on a Raspberry Pi, which
// is a real deployment target here.
const (
	argonMemory  uint32 = 19 * 1024
	argonTime    uint32 = 2
	argonKeyLen  uint32 = 32
	argonSaltLen        = 16
)

var (
	ErrPasswordMismatch = errors.New("password does not match")
	ErrBadHashFormat    = errors.New("credential hash is malformed")
)

// argonParallelism scales with the machine but stays bounded: the published
// parameters assume parallelism around 1, and a very large value would weaken
// the memory cost per lane.
func argonParallelism() uint8 {
	n := runtime.NumCPU()
	if n > 4 {
		n = 4
	}
	if n < 1 {
		n = 1
	}
	return uint8(n)
}

// HashPassword returns a PHC-formatted argon2id hash. The parameters travel
// with the hash, so they can be raised later without invalidating existing
// credentials.
func HashPassword(password string) (string, error) {
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate salt: %w", err)
	}
	p := argonParallelism()
	key := argon2.IDKey([]byte(password), salt, argonTime, argonMemory, p, argonKeyLen)

	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, argonMemory, argonTime, p,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key),
	), nil
}

// VerifyPassword reports whether password matches the encoded hash.
func VerifyPassword(encoded, password string) error {
	params, salt, want, err := decodeHash(encoded)
	if err != nil {
		return err
	}

	got := argon2.IDKey([]byte(password), salt,
		params.time, params.memory, params.parallelism, uint32(len(want)))

	// Constant time: a byte-wise comparison leaks how much of the hash
	// matched, which is enough to reconstruct it one byte at a time.
	if subtle.ConstantTimeCompare(got, want) != 1 {
		return ErrPasswordMismatch
	}
	return nil
}

// NeedsRehash reports whether a stored hash used weaker parameters than the
// current ones. Callers rehash on the next successful login, which is the only
// moment the plaintext is available.
func NeedsRehash(encoded string) bool {
	params, _, _, err := decodeHash(encoded)
	if err != nil {
		return true
	}
	return params.memory < argonMemory || params.time < argonTime
}

type argonParams struct {
	memory      uint32
	time        uint32
	parallelism uint8
}

func decodeHash(encoded string) (argonParams, []byte, []byte, error) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return argonParams{}, nil, nil, ErrBadHashFormat
	}

	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil {
		return argonParams{}, nil, nil, ErrBadHashFormat
	}
	if version != argon2.Version {
		return argonParams{}, nil, nil, fmt.Errorf("%w: unsupported argon2 version %d", ErrBadHashFormat, version)
	}

	var p argonParams
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &p.memory, &p.time, &p.parallelism); err != nil {
		return argonParams{}, nil, nil, ErrBadHashFormat
	}

	salt, err := base64.RawStdEncoding.Strict().DecodeString(parts[4])
	if err != nil {
		return argonParams{}, nil, nil, ErrBadHashFormat
	}
	key, err := base64.RawStdEncoding.Strict().DecodeString(parts[5])
	if err != nil {
		return argonParams{}, nil, nil, ErrBadHashFormat
	}
	if len(salt) == 0 || len(key) == 0 {
		return argonParams{}, nil, nil, ErrBadHashFormat
	}
	return p, salt, key, nil
}

// DummyVerify burns roughly the same work as a real verification. The login
// path calls it when the account does not exist, so a missing account and a
// wrong password take the same time and cannot be told apart by timing.
func DummyVerify(password string) {
	salt := make([]byte, argonSaltLen)
	argon2.IDKey([]byte(password), salt, argonTime, argonMemory, argonParallelism(), argonKeyLen)
}

// generatedPasswordAlphabet excludes the characters that are read back wrong
// from a terminal log: 0/O, 1/l/I, and the shell-significant punctuation that
// would need quoting to paste.
const generatedPasswordAlphabet = "abcdefghijkmnopqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// GeneratedPasswordLength gives roughly 139 bits over the alphabet above.
const GeneratedPasswordLength = 24

// GeneratePassword returns a random password for the bootstrap administrator.
//
// rand.Text is not used: its alphabet is base32, which reads a generated
// password back as a token and includes the digits ruled out above.
func GeneratePassword() (string, error) {
	n := len(generatedPasswordAlphabet)
	// Bytes at or above the last whole multiple of the alphabet are discarded,
	// so every symbol stays equally likely.
	limit := byte(256 - 256%n)

	out := make([]byte, 0, GeneratedPasswordLength)
	buf := make([]byte, GeneratedPasswordLength)
	for len(out) < GeneratedPasswordLength {
		if _, err := rand.Read(buf); err != nil {
			return "", fmt.Errorf("generate password: %w", err)
		}
		for _, b := range buf {
			if b >= limit {
				continue
			}
			out = append(out, generatedPasswordAlphabet[int(b)%n])
			if len(out) == GeneratedPasswordLength {
				break
			}
		}
	}
	return string(out), nil
}
