package pii

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"strings"
)

// Hash returns a deterministic lowercase SHA-256 hex digest of a trimmed sensitive value.
func Hash(val string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(val)))
	return hex.EncodeToString(sum[:])
}

// Last4 returns up to the last 4 characters of val.
func Last4(val string) string {
	s := strings.TrimSpace(val)
	if len(s) <= 4 {
		return s
	}
	return s[len(s)-4:]
}

// Mask returns a masked representation showing only the last 4 digits (e.g. ******1234).
func Mask(last4 string) string {
	if last4 == "" {
		return ""
	}
	return "******" + last4
}

// Encrypt encrypts plaintext with AES-256-GCM when key is 32 bytes; returns nil if key is empty.
func Encrypt(key []byte, plaintext string) ([]byte, error) {
	if len(key) == 0 || plaintext == "" {
		return nil, nil
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("aes cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("aes gcm: %w", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("nonce: %w", err)
	}
	return gcm.Seal(nonce, nonce, []byte(plaintext), nil), nil
}

// Decrypt decrypts an AES-256-GCM ciphertext produced by Encrypt.
func Decrypt(key, ciphertext []byte) (string, error) {
	if len(key) == 0 || len(ciphertext) == 0 {
		return "", nil
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(ciphertext) < gcm.NonceSize() {
		return "", fmt.Errorf("ciphertext too short")
	}
	nonce, body := ciphertext[:gcm.NonceSize()], ciphertext[gcm.NonceSize():]
	out, err := gcm.Open(nil, nonce, body, nil)
	if err != nil {
		return "", err
	}
	return string(out), nil
}
