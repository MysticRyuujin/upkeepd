package config

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const (
	// SecretFile holds the instance secret, the root of the key hierarchy that
	// encrypts provider credentials. Losing it means every stored Google
	// refresh token and iCloud app password becomes undecryptable.
	SecretFile = "instance.key"

	secretBytes = 32
	secretPerm  = 0o600
)

// ErrSecretPermissions reports an instance secret readable beyond its owner.
var ErrSecretPermissions = errors.New("instance secret has permissive file mode")

// LoadOrCreateInstanceSecret returns the instance secret, generating one on
// first run. The generated file is never overwritten: a fresh secret would
// silently orphan every encrypted credential already in the database.
func LoadOrCreateInstanceSecret(dataDir string) ([]byte, error) {
	path := filepath.Join(dataDir, SecretFile)

	switch secret, err := readSecret(path); {
	case err == nil:
		return secret, nil
	case !errors.Is(err, fs.ErrNotExist):
		return nil, err
	}

	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create data directory %s: %w", dataDir, err)
	}

	secret := make([]byte, secretBytes)
	if _, err := rand.Read(secret); err != nil {
		return nil, fmt.Errorf("generate instance secret: %w", err)
	}
	encoded := base64.StdEncoding.EncodeToString(secret) + "\n"

	// O_EXCL so two instances starting together cannot each write a secret and
	// leave one of them encrypting against a key that is about to vanish.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, secretPerm)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return readSecret(path)
		}
		return nil, fmt.Errorf("create %s: %w", path, err)
	}
	if _, err := f.WriteString(encoded); err != nil {
		f.Close()
		return nil, fmt.Errorf("write %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("write %s: %w", path, err)
	}
	return secret, nil
}

func readSecret(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if mode := info.Mode().Perm(); mode&0o077 != 0 {
		return nil, fmt.Errorf("%w: %s is %#o, run: chmod 600 %s",
			ErrSecretPermissions, path, mode, path)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	secret, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	if len(secret) != secretBytes {
		return nil, fmt.Errorf("%s holds %d bytes, want %d", path, len(secret), secretBytes)
	}
	return secret, nil
}
