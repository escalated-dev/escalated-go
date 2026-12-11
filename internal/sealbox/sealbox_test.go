package sealbox

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"testing"
)

func TestSealOpensWithTheSameLabelAndSecretOnly(t *testing.T) {
	sealed, err := Seal("escalated test", []byte("secret"), []byte("sk-123"))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := Open("escalated test", []byte("secret"), sealed)
	if err != nil || string(plain) != "sk-123" {
		t.Fatalf("Open = %q, %v", plain, err)
	}
	if _, err := Open("escalated other", []byte("secret"), sealed); err == nil {
		t.Fatal("opened under another label")
	}
	if _, err := Open("escalated test", []byte("other"), sealed); err == nil {
		t.Fatal("opened under another secret")
	}
	if _, err := Open("escalated test", []byte("secret"), "!!"); !errors.Is(err, ErrNotSealed) {
		t.Fatalf("Open(garbage) = %v, want ErrNotSealed", err)
	}
	if _, err := Seal("escalated test", nil, []byte("x")); !errors.Is(err, ErrNoKey) {
		t.Fatalf("Seal without a key = %v, want ErrNoKey", err)
	}
}

// Values sealed before this package existed (two-factor secrets) must still
// open: the key is sha256(label + NUL + secret), the format nonce||ciphertext.
func TestOpenReadsTheFormatTwoFactorUsedBefore(t *testing.T) {
	secret := []byte("install secret")
	key := sha256.Sum256(append([]byte("escalated two-factor seal\x00"), secret...))
	block, _ := aes.NewCipher(key[:])
	gcm, _ := cipher.NewGCM(block)
	nonce := make([]byte, gcm.NonceSize())
	sealed := base64.RawStdEncoding.EncodeToString(gcm.Seal(nonce, nonce, []byte("JBSWY3DP"), nil))

	plain, err := Open("escalated two-factor seal", secret, sealed)
	if err != nil || string(plain) != "JBSWY3DP" {
		t.Fatalf("Open = %q, %v", plain, err)
	}
}
