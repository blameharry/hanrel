package build

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/blameharry/hanrel/internal/validate"
)

// MaxUpload is the most an uploaded directory may have as a compressed
// archive. The caller caps the stream.
const MaxUpload = 200 << 20

// Limits of what an upload unpacks to. Variables for tests only.
var (
	maxUnpacked      int64 = 1 << 30
	maxUploadEntries       = 50_000
)

const (
	tmpPrefix     = "hanrel-" // of every directory made under WorkDir
	maxUploadPath = 1024
	maxUploadDeep = 64  // directories in one path
	maxUploadName = 255 // bytes of one part, what file systems take
)

// Unpack streams r, a tar.gz of a directory someone uploaded, into a fresh
// 0700 directory under workDir and returns it. The caller removes it. The
// archive is untrusted: it holds regular files, directories and symlinks that
// stay inside, within the limits, or all of it is refused with ErrInvalid and
// nothing is left behind. ctx bounds the work as well as the reading: an archive
// can be small and still long to unpack.
func Unpack(ctx context.Context, workDir string, r io.Reader) (dir string, err error) {
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		return "", err
	}
	if dir, err = os.MkdirTemp(workDir, tmpPrefix+"upload-"); err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.RemoveAll(dir))
			dir = ""
		}
	}()
	// Every write goes through root, which no path or link leads out of. The
	// checks below refuse those with a message, and root is the second lock.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return dir, err
	}
	defer func() { _ = root.Close() }()
	gz, err := gzip.NewReader(r)
	if err != nil {
		return dir, badArchive(err)
	}
	in := &cappedReader{ctx: ctx, r: gz, left: maxUnpacked}
	u := unpacker{root: root, dirs: map[string]bool{}, left: maxUnpacked}
	tr := tar.NewReader(in)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return dir, badArchive(err)
		}
		if err := ctx.Err(); err != nil {
			return dir, err
		}
		if err := u.entry(h, tr); err != nil {
			return dir, err
		}
	}
	// To the end, so that a cut off upload fails its checksum.
	if _, err := io.Copy(io.Discard, in); err != nil {
		return dir, badArchive(err)
	}
	if u.files == 0 {
		return dir, fmt.Errorf("%w: archive: no files", validate.ErrInvalid)
	}
	return dir, nil
}

var errTooBig = errors.New("unpacks to more than 1 GB")

func tooBig() error { return badArchive(errTooBig) }

func badArchive(err error) error {
	return fmt.Errorf("%w: archive: %w", validate.ErrInvalid, err)
}

type unpacker struct {
	root           *os.Root
	dirs           map[string]bool // made so far, so no path is walked twice
	left           int64           // bytes that may still be written
	entries, files int
}

func (u *unpacker) entry(h *tar.Header, r io.Reader) error {
	// Every header counts, also one that adds nothing: each costs work.
	if err := u.count(); err != nil {
		return err
	}
	if h.Typeflag == tar.TypeXGlobalHeader { // git archive writes one; it is no file
		return nil
	}
	name := strings.TrimSuffix(h.Name, "/")
	bad := func(why string) error {
		return fmt.Errorf("%w: archive: %.200q: %s", validate.ErrInvalid, h.Name, why)
	}
	if name == "." && h.Typeflag == tar.TypeDir {
		return nil
	}
	if !fs.ValidPath(name) || name == "." || len(name) > maxUploadPath || !utf8.ValidString(name) || strings.ContainsAny(name, "\\\x00") {
		return bad("must be a relative path inside the directory, without \"..\"")
	}
	if strings.Count(name, "/") > maxUploadDeep {
		return bad(fmt.Sprintf("is more than %d directories deep", maxUploadDeep))
	}
	for part := range strings.SplitSeq(name, "/") {
		if len(part) > maxUploadName {
			return bad(fmt.Sprintf("has a name over %d bytes", maxUploadName))
		}
	}
	if NeverUploaded(name) {
		return bad(".git, node_modules and .env files are never part of an upload")
	}
	// A sparse file is a few bytes that unpack to any size: archive/tar gives
	// its holes as zeros, which no count of the archive's own bytes sees.
	for k := range h.PAXRecords {
		if strings.HasPrefix(k, "GNU.sparse.") {
			return bad("sparse files cannot be uploaded")
		}
	}
	if err := u.parents(path.Dir(name)); err != nil {
		return err
	}
	switch h.Typeflag {
	case tar.TypeDir:
		return u.dir(name)
	case tar.TypeReg:
		// What it will take on the disk, before any of it is written.
		if h.Size < 0 || h.Size > u.left {
			return tooBig()
		}
		u.left -= h.Size
		mode := fs.FileMode(0o644)
		if h.Mode&0o100 != 0 {
			mode = 0o755
		}
		f, err := u.root.OpenFile(filepath.FromSlash(name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			return bad("is in the archive twice")
		}
		if err != nil {
			return err
		}
		_, cerr := io.Copy(f, r)
		if cerr != nil && !isWriteError(cerr) {
			cerr = badArchive(cerr)
		}
		u.files++
		// As a git checkout has it, whatever the umask: a build copies the mode.
		return errors.Join(cerr, f.Chmod(mode), f.Close())
	case tar.TypeSymlink:
		if !linkStays(name, h.Linkname) {
			return bad("a symlink must be relative and stay inside the directory")
		}
		err := u.root.Symlink(filepath.FromSlash(h.Linkname), filepath.FromSlash(name))
		if errors.Is(err, fs.ErrExist) {
			return bad("is in the archive twice")
		}
		return err
	}
	return bad("only files, directories and symlinks can be uploaded")
}

// count counts one more file, link or directory.
func (u *unpacker) count() error {
	if u.entries++; u.entries > maxUploadEntries {
		return fmt.Errorf("%w: archive: more than %d files and directories", validate.ErrInvalid, maxUploadEntries)
	}
	return nil
}

// parents makes dir and what is above it. Each must be a real directory:
// nothing is written through a symlink.
func (u *unpacker) parents(dir string) error {
	if dir == "." {
		return nil
	}
	at := ""
	for part := range strings.SplitSeq(dir, "/") {
		at = path.Join(at, part)
		if err := u.dir(at); err != nil {
			return err
		}
	}
	return nil
}

func (u *unpacker) dir(name string) error {
	if u.dirs[name] {
		return nil
	}
	p := filepath.FromSlash(name)
	fi, err := u.root.Lstat(p)
	switch {
	case err == nil && fi.IsDir():
		return nil
	case err == nil:
		return fmt.Errorf("%w: archive: %.200q: is a directory and something else", validate.ErrInvalid, name)
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	if err := u.count(); err != nil {
		return err
	}
	if err := u.root.Mkdir(p, 0o700); err != nil {
		return err
	}
	u.dirs[name] = true
	return u.root.Chmod(p, 0o755) //nolint:gosec // G302: as in a git checkout; the directory around it is 0700
}

// NeverUploaded reports whether a part of name, a slash separated path, is
// something an upload never holds: git's directory, installed packages, or a
// file with secrets.
func NeverUploaded(name string) bool {
	for part := range strings.SplitSeq(strings.ToLower(name), "/") {
		if part == ".git" || part == "node_modules" || part == ".env" || part == ".envrc" || strings.HasPrefix(part, ".env.") {
			return true
		}
	}
	return false
}

// linkStays reports whether a symlink at name (whose parents are all real
// directories) to target stays in the tree. ".." may only come first: after
// another part it would start from wherever that part, maybe a link itself,
// leads to.
func linkStays(name, target string) bool {
	if target == "" || len(target) > maxUploadPath || path.IsAbs(target) || !utf8.ValidString(target) || strings.ContainsAny(target, "\\\x00") {
		return false
	}
	up, down := 0, false
	for part := range strings.SplitSeq(target, "/") {
		switch part {
		case "", ".":
		case "..":
			if down {
				return false
			}
			up++
		default:
			down = true
		}
	}
	return up <= strings.Count(name, "/")
}

// isWriteError reports whether err comes from writing a file, not from the
// archive.
func isWriteError(err error) bool {
	_, ok := errors.AsType[*fs.PathError](err)
	return ok
}

// cappedReader fails once more than left bytes were read, where a LimitedReader
// would report the end of the file.
type cappedReader struct {
	ctx  context.Context
	r    io.Reader
	left int64
}

func (c *cappedReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := c.r.Read(p)
	if c.left -= int64(n); c.left < 0 {
		return 0, errTooBig
	}
	return n, err
}

// Sweep removes what builds and uploads left in workDir when hanrel was killed.
// Call it before the first build.
func Sweep(workDir string) error {
	es, err := os.ReadDir(workDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range es {
		if e.IsDir() && strings.HasPrefix(e.Name(), tmpPrefix) {
			errs = append(errs, os.RemoveAll(filepath.Join(workDir, e.Name())))
		}
	}
	return errors.Join(errs...)
}
