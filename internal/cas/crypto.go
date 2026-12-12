package cas

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"os"
)

// Encrypted packfile format:
// [OVCE\x01 (5B)][12B random GCM nonce][AES-256-GCM ciphertext + 16B auth tag]
var ovceMagic = []byte{'O', 'V', 'C', 'E', 1}

// ParseEncryptKeyHex decodes a 64-hex-character (32-byte) AES-256 key.
// If keyHex is empty, it falls back to OVERLAYCAS_ENCRYPT_KEY env var.
// Returns (nil, nil) when encryption is disabled.
func ParseEncryptKeyHex(keyHex string) ([]byte, error) {
	if keyHex == "" {
		keyHex = os.Getenv("OVERLAYCAS_ENCRYPT_KEY")
	}
	if keyHex == "" {
		return nil, nil
	}
	key, err := hex.DecodeString(keyHex)
	if err != nil {
		return nil, fmt.Errorf("invalid AES-256 key hex: %w", err)
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("invalid AES-256 key length: got %d bytes, want 32 bytes (64 hex chars)", len(key))
	}
	return key, nil
}

func IsEncryptedPack(data []byte) bool {
	return bytes.HasPrefix(data, ovceMagic)
}

func newPackGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// EncryptPackInto encrypts plaintext into caller-reused dst[:0] using a prebuilt AEAD.
func EncryptPackInto(dst, plaintext []byte, gcm cipher.AEAD) ([]byte, error) {
	nonceSize := gcm.NonceSize()
	needed := len(ovceMagic) + nonceSize + len(plaintext) + gcm.Overhead()
	if cap(dst) < needed {
		dst = make([]byte, len(ovceMagic)+nonceSize, needed)
	} else {
		dst = dst[:len(ovceMagic)+nonceSize]
	}
	copy(dst, ovceMagic)
	nonce := dst[len(ovceMagic) : len(ovceMagic)+nonceSize]
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	return gcm.Seal(dst, nonce, plaintext, ovceMagic), nil
}

func EncryptPack(plaintext, key []byte) ([]byte, error) {
	gcm, err := newPackGCM(key)
	if err != nil {
		return nil, err
	}
	return EncryptPackInto(nil, plaintext, gcm)
}

// DecryptPackInPlace decrypts an OVCE\x01 packfile in-place (zero extra allocation)
// when gcm is provided, returning the plaintext subslice of data.
func DecryptPackInPlace(data []byte, gcm cipher.AEAD) ([]byte, error) {
	if !IsEncryptedPack(data) {
		return data, nil
	}
	if gcm == nil {
		return nil, fmt.Errorf("encrypted packfile requires 32-byte AES-256-GCM key (--encrypt-key-hex or OVERLAYCAS_ENCRYPT_KEY)")
	}
	nonceSize := gcm.NonceSize()
	headerLen := len(ovceMagic) + nonceSize
	if len(data) < headerLen+gcm.Overhead() {
		return nil, fmt.Errorf("corruption: truncated encrypted packfile")
	}
	nonce := data[len(ovceMagic):headerLen]
	ciphertext := data[headerLen:]
	// Decrypt in-place into ciphertext[:0] to avoid allocating a second 4 MiB buffer!
	plain, err := gcm.Open(ciphertext[:0], nonce, ciphertext, ovceMagic)
	if err != nil {
		return nil, fmt.Errorf("corruption/auth failure decrypting packfile: %w", err)
	}
	return plain, nil
}

func DecryptPack(data, key []byte) ([]byte, error) {
	if !IsEncryptedPack(data) {
		return data, nil
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("encrypted packfile requires 32-byte AES-256-GCM key (--encrypt-key-hex or OVERLAYCAS_ENCRYPT_KEY)")
	}
	gcm, err := newPackGCM(key)
	if err != nil {
		return nil, err
	}
	return DecryptPackInPlace(data, gcm)
}
