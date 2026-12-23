package build

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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
func sized(name string, n int64) tar.Header {
	return tar.Header{Name: name, Typeflag: tar.TypeReg, Size: n}
}

// sparse is an archive of one sparse file, as GNU tar writes them. archive/tar
// refuses to write one, so its header is made by hand.
func sparse(t *testing.T, records map[string]string, body string) []byte {
	t.Helper()
	var pax strings.Builder
	for _, k := range slices.Sorted(maps.Keys(records)) {
		rec := " " + k + "=" + records[k] + "\n"
		n := len(rec) + 1
		for len(strconv.Itoa(n))+len(rec) != n {
			n++
		}
		pax.WriteString(strconv.Itoa(n) + rec)
	}
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	block := func(name string, flag byte, data string) {
		h := make([]byte, 512)
		copy(h, name)
		copy(h[100:], "0000644\x000000000\x000000000\x00")
		copy(h[124:], fmt.Sprintf("%011o\x00%011o\x00", len(data), 0))
		copy(h[148:], "        ")
		h[156] = flag
		copy(h[257:], "ustar\x0000")
		sum := 0
		for _, c := range h {
			sum += int(c)
		}
		copy(h[148:], fmt.Sprintf("%06o\x00 ", sum))
		_, _ = gz.Write(h)
		_, _ = io.WriteString(gz, data+strings.Repeat("\x00", (512-len(data)%512)%512))
	}
	block("PaxHeaders/holes", 'x', pax.String())
	block("GNUSparseFile/holes", '0', body)
	_, _ = gz.Write(make([]byte, 1024))
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func link(name, to string) tar.Header {
	return tar.Header{Name: name, Typeflag: tar.TypeSymlink, Linkname: to}
}

func TestUnpack(t *testing.T) {
	work := filepath.Join(t.TempDir(), "builds")
	exe := file("bin/run")
	exe.Mode = 0o4777 // setuid is not kept
	dir, err := Unpack(t.Context(), work, bytes.NewReader(archive(t, tar.Header{Name: "./", Typeflag: tar.TypeDir}, file("a/b/c.txt"), tar.Header{Name: "a/", Typeflag: tar.TypeDir}, exe, link("a/up", "../bin/run"), link("a/b/top", "../.."), link("self", "a/b"))))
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
		"absolute":                  archive(t, file("/etc/passwd")),
		"dot dot":                   archive(t, file("../x")),
		"dot dot inside":            archive(t, file("a/../../x")),
		"dot":                       archive(t, file("a/./x")),
		"backslash":                 archive(t, file(`..\x`)),
		"long":                      archive(t, file(strings.Repeat("a/", 600)+"x")),
		"twice":                     archive(t, file("a"), file("a")),
		"file as directory":         archive(t, file("a"), file("a/b")),
		"through a link":            archive(t, tar.Header{Name: "d", Typeflag: tar.TypeDir}, link("l", "d"), file("l/x")),
		"over a link":               archive(t, file("a"), link("l", "a"), file("l")),
		"link away":                 archive(t, file("a"), link("l", "../../etc/passwd")),
		"link absolute":             archive(t, file("a"), link("l", "/etc/passwd")),
		"link via a link":           archive(t, file("a/b/c"), link("a/b/top", "../.."), link("l", "a/b/top/../x")),
		"hard link":                 archive(t, file("a"), tar.Header{Name: "h", Typeflag: tar.TypeLink, Linkname: "a"}),
		"device":                    archive(t, file("a"), tar.Header{Name: "d", Typeflag: tar.TypeChar, Devmajor: 1, Devminor: 3}),
		"block device":              archive(t, file("a"), tar.Header{Name: "d", Typeflag: tar.TypeBlock}),
		"fifo":                      archive(t, file("a"), tar.Header{Name: "p", Typeflag: tar.TypeFifo}),
		"git":                       archive(t, file(".git/config")),
		"git in another case":       archive(t, file("sub/.GIT/config")),
		"env":                       archive(t, file("app/.env")),
		"env.production":            archive(t, file(".env.production")),
		"node_modules":              archive(t, file("web/node_modules/x/index.js")),
		"too big":                   archive(t, big),
		"too many":                  archive(t, many...),
		"too many directories":      archive(t, file(strings.Repeat("d/", 30)+"x")),
		"empty":                     archive(t),
		"only directories":          archive(t, tar.Header{Name: "d", Typeflag: tar.TypeDir}),
		"too deep":                  archive(t, file(strings.Repeat("d/", 65)+"x")),
		"name too long":             archive(t, file(strings.Repeat("n", 256))),
		"envrc":                     archive(t, file("app/.envrc")),
		"sparse 0.1":                sparse(t, map[string]string{"GNU.sparse.major": "0", "GNU.sparse.minor": "1", "GNU.sparse.name": "holes", "GNU.sparse.size": "62914560", "GNU.sparse.numblocks": "1", "GNU.sparse.map": "0,1"}, "x"),
		"sparse 1.0":                sparse(t, map[string]string{"GNU.sparse.major": "1", "GNU.sparse.minor": "0", "GNU.sparse.name": "holes", "GNU.sparse.realsize": "62914560"}, "1\n0\n1\n"+strings.Repeat("\x00", 506)+"x"),
		"sparse, small":             sparse(t, map[string]string{"GNU.sparse.major": "0", "GNU.sparse.minor": "1", "GNU.sparse.name": "holes", "GNU.sparse.size": "4096", "GNU.sparse.numblocks": "1", "GNU.sparse.map": "0,1"}, "x"),
		"one directory named again": archive(t, slices.Repeat([]tar.Header{{Name: "d", Typeflag: tar.TypeDir}}, 21)...),
		"big in all":                archive(t, sized("a", 600<<10), sized("b", 600<<10)),
		"cut off":                   whole[:len(whole)-6],
		"not gzip":                  []byte("PK\x03\x04 a zip file"),
		"nothing":                   nil,
	} {
		t.Run(name, func(t *testing.T) {
			top := t.TempDir()
			work := filepath.Join(top, "builds")
			dir, err := Unpack(t.Context(), work, bytes.NewReader(body))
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
	if _, err := Unpack(t.Context(), t.TempDir(), r); !errors.Is(err, validate.ErrInvalid) || !strings.Contains(err.Error(), "more than 1 GB") {
		t.Fatalf("bomb: %v", err)
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// A cancelled or late upload stops between two entries and leaves nothing.
func TestUnpackStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	work := t.TempDir()
	if _, err := Unpack(ctx, work, bytes.NewReader(archive(t, file("a")))); !errors.Is(err, context.Canceled) {
		t.Errorf("Unpack = %v", err)
	}
	if left, _ := os.ReadDir(work); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}
