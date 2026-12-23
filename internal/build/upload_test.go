package build

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/validate"
)

func archive(t *testing.T, hs ...tar.Header) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	w := tar.NewWriter(gz)
	for _, h := range hs {
		body := "x"
		if h.Typeflag != tar.TypeReg {
			body = ""
		}
		if h.Size == 0 {
			h.Size = int64(len(body))
		} else {
			body = strings.Repeat("x", int(h.Size))
		}
		if h.Mode == 0 {
			h.Mode = 0o644
		}
		if err := w.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(w.Close(), gz.Close()); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func file(name string) tar.Header { return tar.Header{Name: name, Typeflag: tar.TypeReg} }
func link(name, to string) tar.Header {
	return tar.Header{Name: name, Typeflag: tar.TypeSymlink, Linkname: to}
}

func TestUnpack(t *testing.T) {
	work := filepath.Join(t.TempDir(), "builds")
	exe := file("bin/run")
	exe.Mode = 0o4777 // setuid is not kept
	dir, err := Unpack(work, bytes.NewReader(archive(t, tar.Header{Name: "./", Typeflag: tar.TypeDir}, file("a/b/c.txt"), tar.Header{Name: "a/", Typeflag: tar.TypeDir}, exe, link("a/up", "../bin/run"), link("a/b/top", "../.."), link("self", "a/b"))))
	if err != nil {
		t.Fatal(err)
	}
	for name, mode := range map[string]os.FileMode{".": 0o700, "a": 0o755, "a/b/c.txt": 0o644, "bin/run": 0o755} {
		if fi, err := os.Lstat(filepath.Join(dir, name)); err != nil || fi.Mode()&^os.ModeDir != mode {
			t.Errorf("%s: %v %v, want %v", name, fi.Mode(), err, mode)
		}
	}
	//nolint:gosec // G304: the test's own temp dir
	if b, err := os.ReadFile(filepath.Join(dir, "a/up")); err != nil || string(b) != "x" {
		t.Errorf("link: %q %v", b, err)
	}
	if err := Sweep(work); err != nil {
		t.Fatal(err)
	}
	if es, _ := os.ReadDir(work); len(es) != 0 {
		t.Errorf("a crash left %v", es)
	}
	if err := Sweep(filepath.Join(work, "missing")); err != nil {
		t.Error(err)
	}
}

func TestUnpackRefuses(t *testing.T) {
	bytesWas, entriesWas := maxUnpacked, maxUploadEntries
	maxUnpacked, maxUploadEntries = 1<<20, 20
	t.Cleanup(func() { maxUnpacked, maxUploadEntries = bytesWas, entriesWas })

	big := file("big")
	big.Size = 1<<20 + 1
	many := make([]tar.Header, 21)
	for i := range many {
		many[i] = file("f" + string(rune('a'+i)))
	}
	whole := archive(t, file("a"), file("b"))
	for name, body := range map[string][]byte{
		"absolute":             archive(t, file("/etc/passwd")),
		"dot dot":              archive(t, file("../x")),
		"dot dot inside":       archive(t, file("a/../../x")),
		"dot":                  archive(t, file("a/./x")),
		"backslash":            archive(t, file(`..\x`)),
		"long":                 archive(t, file(strings.Repeat("a/", 600)+"x")),
		"twice":                archive(t, file("a"), file("a")),
		"file as directory":    archive(t, file("a"), file("a/b")),
		"through a link":       archive(t, tar.Header{Name: "d", Typeflag: tar.TypeDir}, link("l", "d"), file("l/x")),
		"over a link":          archive(t, file("a"), link("l", "a"), file("l")),
		"link away":            archive(t, file("a"), link("l", "../../etc/passwd")),
		"link absolute":        archive(t, file("a"), link("l", "/etc/passwd")),
		"link via a link":      archive(t, file("a/b/c"), link("a/b/top", "../.."), link("l", "a/b/top/../x")),
		"hard link":            archive(t, file("a"), tar.Header{Name: "h", Typeflag: tar.TypeLink, Linkname: "a"}),
		"device":               archive(t, file("a"), tar.Header{Name: "d", Typeflag: tar.TypeChar, Devmajor: 1, Devminor: 3}),
		"block device":         archive(t, file("a"), tar.Header{Name: "d", Typeflag: tar.TypeBlock}),
		"fifo":                 archive(t, file("a"), tar.Header{Name: "p", Typeflag: tar.TypeFifo}),
		"git":                  archive(t, file(".git/config")),
		"git in another case":  archive(t, file("sub/.GIT/config")),
		"env":                  archive(t, file("app/.env")),
		"env.production":       archive(t, file(".env.production")),
		"node_modules":         archive(t, file("web/node_modules/x/index.js")),
		"too big":              archive(t, big),
		"too many":             archive(t, many...),
		"too many directories": archive(t, file(strings.Repeat("d/", 30)+"x")),
		"empty":                archive(t),
		"only directories":     archive(t, tar.Header{Name: "d", Typeflag: tar.TypeDir}),
		"cut off":              whole[:len(whole)-6],
		"not gzip":             []byte("PK\x03\x04 a zip file"),
		"nothing":              nil,
	} {
		t.Run(name, func(t *testing.T) {
			top := t.TempDir()
			work := filepath.Join(top, "builds")
			dir, err := Unpack(work, bytes.NewReader(body))
			if !errors.Is(err, validate.ErrInvalid) || dir != "" {
				t.Fatalf("Unpack = %q, %v", dir, err)
			}
			left, _ := filepath.Glob(filepath.Join(top, "*"))
			inside, _ := os.ReadDir(work)
			if len(left) != 1 || len(inside) != 0 {
				t.Fatalf("left behind: %v %v", left, inside)
			}
		})
	}
}

// A compressed bomb stops at the limit instead of filling the disk.
func TestUnpackBomb(t *testing.T) {
	was := maxUnpacked
	maxUnpacked = 1 << 20
	t.Cleanup(func() { maxUnpacked = was })
	h := file("zeros")
	h.Size = 256 << 20
	r, w := io.Pipe()
	go func() {
		gz := gzip.NewWriter(w)
		tw := tar.NewWriter(gz)
		_ = tw.WriteHeader(&h)
		_, err := io.CopyN(tw, zeros{}, h.Size)
		_ = w.CloseWithError(errors.Join(err, tw.Close(), gz.Close()))
	}()
	defer func() { _ = r.Close() }()
	if _, err := Unpack(t.TempDir(), r); !errors.Is(err, validate.ErrInvalid) || !strings.Contains(err.Error(), "more than 1 MB") {
		t.Fatalf("bomb: %v", err)
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }
