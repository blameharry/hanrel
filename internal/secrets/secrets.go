// Package secrets holds the master key file, sealing of env values, and log redaction.
package secrets

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sync"
)

const keySize = 32

// LoadOrCreateKey reads the 32-byte key at path, creating it (mode 0600) if it
// does not exist. An existing key that is the wrong size, not a regular file,
// or readable by group or others is an error.
func LoadOrCreateKey(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		key := make([]byte, keySize)
		rand.Read(key)
		if _, err := f.Write(key); err != nil {
			f.Close()
			os.Remove(path)
			return nil, fmt.Errorf("write key file: %w", err)
		}
		if err := f.Close(); err != nil {
			os.Remove(path)
			return nil, fmt.Errorf("write key file: %w", err)
		}
		return key, nil
	}
	if !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("create key file: %w", err)
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("stat key file: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return nil, errors.New("key file is not a regular file")
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("key file %s has mode %v; it must not be group or world accessible (chmod 600)", path, fi.Mode().Perm())
	}
	key, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read key file: %w", err)
	}
	if len(key) != keySize {
		return nil, fmt.Errorf("key file must be %d bytes, got %d", keySize, len(key))
	}
	return key, nil
}

func gcm(key []byte) (cipher.AEAD, error) {
	if len(key) != keySize {
		return nil, fmt.Errorf("key must be %d bytes", keySize)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block) // 12-byte random nonce, prefixed to the output
}

// Seal encrypts plaintext with AES-256-GCM. The output is nonce || ciphertext || tag.
func Seal(key, plaintext []byte) ([]byte, error) {
	aead, err := gcm(key)
	if err != nil {
		return nil, err
	}
	return aead.Seal(nil, nil, plaintext, nil), nil
}

// Open decrypts the output of Seal. Tampered input is an error.
func Open(key, sealed []byte) ([]byte, error) {
	aead, err := gcm(key)
	if err != nil {
		return nil, err
	}
	plain, err := aead.Open(nil, nil, sealed, nil)
	if err != nil {
		return nil, errors.New("decrypt: authentication failed")
	}
	return plain, nil
}

// maxLine caps buffering of a line with no newline.
const maxLine = 64 << 10

var redacted = []byte("[redacted]")

type redactor struct {
	mu     sync.Mutex
	w      io.Writer
	values [][]byte
	keep   int // bytes held back when flushing a capped line, so a value split across the cut is still caught
	buf    []byte
}

// Redactor returns a writer that buffers by line and replaces each value of
// length >= 4 with "[redacted]" before writing to w. Close flushes the rest.
func Redactor(w io.Writer, values [][]byte) io.WriteCloser {
	r := &redactor{w: w}
	for _, v := range values {
		if len(v) >= 4 {
			r.values = append(r.values, bytes.Clone(v))
			r.keep = max(r.keep, len(v)-1)
		}
	}
	// Longest first, so a value that contains another is replaced whole.
	slices.SortFunc(r.values, func(a, b []byte) int { return len(b) - len(a) })
	return r
}

func (r *redactor) redact(b []byte) []byte {
	for _, v := range r.values {
		b = bytes.ReplaceAll(b, v, redacted)
	}
	return b
}

func (r *redactor) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf = append(r.buf, p...)
	if i := bytes.LastIndexByte(r.buf, '\n'); i >= 0 {
		if _, err := r.w.Write(r.redact(r.buf[:i+1])); err != nil {
			return 0, err
		}
		r.buf = slices.Clone(r.buf[i+1:])
	}
	if len(r.buf) > maxLine {
		b := r.redact(r.buf)
		cut := max(len(b)-r.keep, 0)
		if _, err := r.w.Write(b[:cut]); err != nil {
			return 0, err
		}
		r.buf = slices.Clone(b[cut:])
	}
	return len(p), nil
}

func (r *redactor) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.buf) == 0 {
		return nil
	}
	_, err := r.w.Write(r.redact(r.buf))
	r.buf = nil
	return err
}
