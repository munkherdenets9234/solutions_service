// Package secretbox seals short secrets (such as OAuth tokens) with AES-256-GCM
// for storage. Errors never contain plaintext or key material.
package secretbox

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
)

const keySize = 32

var (
	// ErrKeyLength is returned by New when the key is not 32 bytes.
	ErrKeyLength = errors.New("secretbox: key must be 32 bytes")
	// ErrOpen is returned for any failure to decode or authenticate sealed data.
	ErrOpen = errors.New("secretbox: cannot open sealed value")
)

// Box seals and opens strings with a fixed key.
type Box struct {
	aead cipher.AEAD
	key  []byte
}

// New returns a Box for a 32-byte key (AES-256).
func New(key []byte) (*Box, error) {
	if len(key) != keySize {
		return nil, ErrKeyLength
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, errors.New("secretbox: cipher init failed")
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, errors.New("secretbox: cipher init failed")
	}
	return &Box{aead: aead, key: append([]byte(nil), key...)}, nil
}

// Seal encrypts plaintext with a fresh random nonce and returns
// base64(nonce || ciphertext).
func (b *Box) Seal(plaintext string) (string, error) {
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", errors.New("secretbox: nonce generation failed")
	}
	out := b.aead.Seal(nonce, nonce, []byte(plaintext), nil)
	return base64.StdEncoding.EncodeToString(out), nil
}

// Open decodes and authenticates a value produced by Seal.
func (b *Box) Open(sealed string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil {
		return "", ErrOpen
	}
	n := b.aead.NonceSize()
	if len(raw) < n+b.aead.Overhead() {
		return "", ErrOpen
	}
	pt, err := b.aead.Open(nil, raw[:n], raw[n:], nil)
	if err != nil {
		return "", ErrOpen
	}
	return string(pt), nil
}

// Sign returns an HMAC-SHA256 of msg under a key derived from the box key for
// the given purpose, so signatures made for one purpose never verify for another.
func (b *Box) Sign(purpose string, msg []byte) []byte {
	d := hmac.New(sha256.New, b.key)
	d.Write([]byte("secretbox/sign/" + purpose))
	k := d.Sum(nil)
	m := hmac.New(sha256.New, k)
	m.Write(msg)
	return m.Sum(nil)
}
