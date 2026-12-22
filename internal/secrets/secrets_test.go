package secrets

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func require(t *testing.T, ok bool, format string, args ...any) {
	t.Helper()
	if !ok {
		t.Fatalf(format, args...)
	}
}

func TestSealOpen(t *testing.T) {
	key := bytes.Repeat([]byte{7}, 32)
	plain := []byte("postgres://u:hunter2@db/x")
	sealed, err := Seal(key, plain)
	require(t, err == nil, "seal: %v", err)
	require(t, !bytes.Contains(sealed, plain), "sealed bytes contain plaintext")
	got, err := Open(key, sealed)
	require(t, err == nil && bytes.Equal(got, plain), "round trip: %q %v", got, err)
	sealed[len(sealed)-1] ^= 1
	_, err = Open(key, sealed)
	require(t, err != nil, "tampered ciphertext must fail")
	_, err = Seal(key[:16], plain)
	require(t, err != nil, "a 16-byte key must be rejected")
}

func TestKeyFilePrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key")
	k1, err := LoadOrCreateKey(path)
	require(t, err == nil && len(k1) == 32, "create: %v", err)
	k2, err := LoadOrCreateKey(path)
	require(t, err == nil && bytes.Equal(k1, k2), "second load differs: %v", err)
	fi, err := os.Stat(path)
	require(t, err == nil && fi.Mode().Perm() == 0o600, "mode = %v, %v", fi.Mode(), err)
	require(t, os.Chmod(path, 0o644) == nil, "chmod") //nolint:gosec // test deliberately loosens the mode to prove LoadOrCreateKey rejects it
	_, err = LoadOrCreateKey(path)
	require(t, err != nil, "world readable key must be rejected")
	require(t, os.Chmod(path, 0o600) == nil && os.WriteFile(path, []byte("short"), 0o600) == nil, "rewrite")
	_, err = LoadOrCreateKey(path)
	require(t, err != nil, "short key must be rejected")
}

func TestRedactor(t *testing.T) {
	var out bytes.Buffer
	w := Redactor(&out, [][]byte{[]byte("hunter2"), []byte("abc")})
	for _, chunk := range []string{"pw=hun", "ter2\n"} {
		n, err := w.Write([]byte(chunk))
		require(t, err == nil && n == len(chunk), "write: %d %v", n, err)
	}
	require(t, w.Close() == nil, "close")
	require(t, out.String() == "pw=[redacted]\n", "got %q", out.String())

	out.Reset()
	w = Redactor(&out, [][]byte{[]byte("hunter2")})
	mustWrite(t, w, []byte("tail hunter2"))
	require(t, out.Len() == 0, "partial line written early: %q", out.String())
	require(t, w.Close() == nil, "close")
	require(t, out.String() == "tail [redacted]", "close must flush redacted: %q", out.String())

	out.Reset()
	w = Redactor(&out, [][]byte{[]byte("hunter2")})
	long := bytes.Repeat([]byte("x"), maxLine)
	mustWrite(t, w, append(long, "hun"...))
	mustWrite(t, w, []byte("ter2 and more"))
	require(t, w.Close() == nil, "close")
	require(t, !bytes.Contains(out.Bytes(), []byte("hunter2")) && bytes.HasSuffix(out.Bytes(), []byte("[redacted] and more")), "secret across the line cap leaked")

	out.Reset()
	w = Redactor(&out, [][]byte{[]byte("line-one-key\nline-two-key")})
	mustWrite(t, w, []byte("x line-one-key\n"))
	mustWrite(t, w, []byte("line-two-key\n"))
	require(t, w.Close() == nil, "close")
	require(t, !bytes.Contains(out.Bytes(), []byte("line-one")) && !bytes.Contains(out.Bytes(), []byte("line-two")), "multi-line secret leaked: %q", out.String())

	out.Reset()
	w = Redactor(&out, [][]byte{[]byte("xyzhunter"), []byte("hunter2pass")})
	mustWrite(t, w, []byte("xyzhunter2pass"))
	require(t, w.Close() == nil, "close")
	require(t, out.String() == "[redacted]", "overlapping secrets leaked: %q", out.String())
}

func mustWrite(t *testing.T, w io.Writer, b []byte) {
	t.Helper()
	_, err := w.Write(b)
	require(t, err == nil, "write: %v", err)
}
