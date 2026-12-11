// Package sealbox encrypts small secrets for storage: AES-256-GCM under a key
// derived from an install secret and a label, with a random nonce, encoded as
// unpadded standard base64 (nonce, then ciphertext and tag).
//
// The label keeps uses apart: a value sealed for one label does not open under
// another, even with the same secret.
package sealbox

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
)

// ErrNoKey is returned when the secret is empty.
var ErrNoKey = errors.New("sealbox: no key")

// ErrNotSealed is returned by Open for text that is not a sealed value.
var ErrNotSealed = errors.New("not a sealed value")

func aead(label string, secret []byte) (cipher.AEAD, error) {
	if len(secret) == 0 {
		return nil, ErrNoKey
	}
	material := make([]byte, 0, len(label)+1+len(secret))
	material = append(append(append(material, label...), 0), secret...)
	key := sha256.Sum256(material)
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Seal encrypts plain under the key for label and secret.
func Seal(label string, secret, plain []byte) (string, error) {
	gcm, err := aead(label, secret)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	return base64.RawStdEncoding.EncodeToString(gcm.Seal(nonce, nonce, plain, nil)), nil
}

// Open decrypts a value Seal produced with the same label and secret.
func Open(label string, secret []byte, sealed string) ([]byte, error) {
	gcm, err := aead(label, secret)
	if err != nil {
		return nil, err
	}
	raw, err := base64.RawStdEncoding.DecodeString(sealed)
	if err != nil || len(raw) < gcm.NonceSize() {
		return nil, ErrNotSealed
	}
	return gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], nil)
}
