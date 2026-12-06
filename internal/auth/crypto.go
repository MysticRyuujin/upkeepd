package auth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
)

// ErrDecrypt is returned for any decryption failure. It is deliberately
// single: distinguishing "wrong key" from "corrupt data" from "bad tag" tells
// an attacker which part of a forged ciphertext to change next.
var ErrDecrypt = errors.New("cannot decrypt")

// Cipher encrypts secrets held on behalf of a user: Google refresh tokens,
// iCloud app passwords, and TOTP seeds. The key derives from the instance
// secret, so a stolen database without the key file yields nothing usable.
type Cipher struct {
	aead cipher.AEAD
}

// NewCipher builds a cipher for one purpose. Purposes must be distinct so a
// ciphertext cannot be moved from one field to another.
func NewCipher(instanceSecret []byte, purpose string) (*Cipher, error) {
	block, err := aes.NewCipher(DeriveKey(instanceSecret, purpose))
	if err != nil {
		return nil, fmt.Errorf("build cipher: %w", err)
	}
	// GCM rather than CBC: authenticated, so a tampered ciphertext is
	// rejected instead of decrypting to attacker-chosen plaintext.
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("build AEAD: %w", err)
	}
	return &Cipher{aead: aead}, nil
}

// Encrypt seals plaintext, binding it to associatedData. Passing the owning
// row's id as associatedData stops a ciphertext being copied from one user's
// row to another's and still decrypting.
func (c *Cipher) Encrypt(plaintext, associatedData []byte) ([]byte, error) {
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("generate nonce: %w", err)
	}
	// The nonce is prepended, not stored separately: keeping them together
	// makes it impossible to pair a ciphertext with the wrong nonce.
	return c.aead.Seal(nonce, nonce, plaintext, associatedData), nil
}

// Decrypt opens a ciphertext produced by Encrypt with the same purpose and
// associated data.
func (c *Cipher) Decrypt(ciphertext, associatedData []byte) ([]byte, error) {
	n := c.aead.NonceSize()
	if len(ciphertext) < n {
		return nil, ErrDecrypt
	}
	plaintext, err := c.aead.Open(nil, ciphertext[:n], ciphertext[n:], associatedData)
	if err != nil {
		return nil, ErrDecrypt
	}
	return plaintext, nil
}
