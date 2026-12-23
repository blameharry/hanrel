package data

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/runtime"
)

// EngineError is a client command that failed in a database's container. It
// carries the engine's error code and nothing else of what the command said:
// that quotes the rows it failed on.
type EngineError struct {
	Exit int
	Code string // an SQLSTATE such as 23505, or a Redis error word such as OOM; "" if there was none
}

func (e *EngineError) Error() string {
	if e.Code != "" {
		return "the database answered with error " + e.Code
	}
	return fmt.Sprintf("the database's client failed with exit code %d", e.Exit)
}

var (
	sqlstateRe  = regexp.MustCompile(`(?m)(?:ERROR|FATAL|PANIC):\s+([0-9A-Z]{5})\s*$`)
	redisWordRe = regexp.MustCompile(`(?m)^(?:\(error\) )?(NOAUTH|WRONGPASS|NOPERM|OOM|MISCONF|LOADING|READONLY|BUSY|ERR)\b`)
)

// pg_restore has no option to print an error's code, so the sentence Postgres
// words it with stands for it. Only the code is ever shown.
var phrases = []struct {
	re   *regexp.Regexp
	code string
}{
	{regexp.MustCompile(`ERROR:\s+duplicate key value violates unique constraint`), "23505"},
	{regexp.MustCompile(`ERROR:\s+(new row for|check constraint).* (violates check constraint|is violated by some row)`), "23514"},
	{regexp.MustCompile(`ERROR:\s+insert or update on table .* violates foreign key constraint`), "23503"},
	{regexp.MustCompile(`ERROR:\s+null value in column .* violates not-null constraint`), "23502"},
	{regexp.MustCompile(`ERROR:\s+permission denied`), "42501"},
	{regexp.MustCompile(`ERROR:\s+(extension|type|function|schema|relation) .* (does not exist|is not available)`), "42704"},
	{regexp.MustCompile(`could not (extend|write to) file .*No space left on device`), "53100"},
}

// exec is Runner.Exec with a failed command turned into an EngineError.
func (m *Manager) exec(ctx context.Context, container string, s runtime.ExecSpec) error {
	err := m.Runner.Exec(ctx, container, s)
	x := (*runtime.ErrExec)(nil)
	if !errors.As(err, &x) {
		return err
	}
	e := &EngineError{Exit: x.Code}
	for _, re := range []*regexp.Regexp{sqlstateRe, redisWordRe} {
		if g := re.FindStringSubmatch(x.Stderr); g != nil {
			e.Code = g[1]
			return e
		}
	}
	for _, p := range phrases {
		if p.re.MatchString(x.Stderr) {
			e.Code = p.code
			break
		}
	}
	return e
}

const defaultStall = 5 * time.Minute

var errStalled = errors.New("it made no progress for too long and was stopped")

// progress is told what moves through a transfer that watch bounds.
type progress struct{ last atomic.Int64 }

func (p *progress) moved() { p.last.Store(time.Now().UnixNano()) }

// inputDone ends the wait for progress: the rest, such as the index builds of a
// restore, is work that shows none, and only the total limit holds for it.
func (p *progress) inputDone() { p.last.Store(-1) }

// watch bounds a transfer by a total limit, and by m.Stall without progress: a
// slow large dump goes on, and one stuck on a locked table or a dead bucket does
// not hold its slot. The context it returns ends with the reason.
func (m *Manager) watch(ctx context.Context, limit time.Duration) (_ context.Context, p *progress, stop func()) {
	stall := m.Stall
	if stall == 0 {
		stall = defaultStall
	}
	ctx, cancel := context.WithCancelCause(ctx)
	ctx, stopLimit := context.WithTimeoutCause(ctx, limit, fmt.Errorf("it took longer than %v and was stopped", limit))
	p = &progress{}
	p.moved()
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(max(stall/10, time.Millisecond))
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				if last := p.last.Load(); last >= 0 && time.Since(time.Unix(0, last)) > stall {
					cancel(errStalled)
					return
				}
			}
		}
	}()
	return ctx, p, func() {
		close(done)
		stopLimit()
		cancel(nil)
	}
}

// cause is why ctx ended when it did, else err.
func cause(ctx context.Context, err error) error {
	if err != nil && ctx.Err() != nil {
		return context.Cause(ctx)
	}
	return err
}

type movingReader struct {
	io.Reader
	p *progress
}

func (r movingReader) Read(b []byte) (int, error) {
	r.p.moved()
	return r.Reader.Read(b)
}

// restoreInput is the dump a restore reads: once it is all read, the server's
// own work begins.
type restoreInput struct {
	io.Reader
	p *progress
}

func (r restoreInput) Read(b []byte) (int, error) {
	r.p.moved()
	n, err := r.Reader.Read(b)
	if err != nil {
		r.p.inputDone()
	}
	return n, err
}

type movingWriter struct {
	io.Writer
	p *progress
}

func (w movingWriter) Write(b []byte) (int, error) {
	w.p.moved()
	return w.Writer.Write(b)
}

// reserve is what backups and restores leave free for everything else on the
// disk, the databases above all.
const reserve = 1 << 30

// room fails unless need bytes and the reserve are free in the data directory.
// ponytail: an estimate made once, and Docker's volumes are assumed to be on
// the same disk; a run that fills the disk anyway fails and is cleaned up.
func (m *Manager) room(need int64) error {
	got, err := m.free(m.DataDir)
	if err != nil {
		return fmt.Errorf("free disk space: %w", err)
	}
	if want := uint64(max(need, 0)) + reserve; got < want { //nolint:gosec // G115: not negative
		return fmt.Errorf("not enough free disk space: %d MiB, needs %d MiB", got>>20, want>>20)
	}
	return nil
}

func (m *Manager) free(path string) (uint64, error) {
	if m.Free != nil {
		return m.Free(path)
	}
	s, err := freeSpace(path)
	return s.Free, err
}

func freeSpace(path string) (deploy.DiskSpace, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return deploy.DiskSpace{}, err
	}
	return deploy.DiskSpace{Free: uint64(st.Bavail) * uint64(st.Bsize), Inodes: st.Ffree, InodesTotal: st.Files}, nil //nolint:gosec,unconvert // G115: the types differ by OS, and neither is negative
}
