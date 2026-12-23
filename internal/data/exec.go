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
			break
		}
	}
	return e
}

const defaultStall = 5 * time.Minute

var errStalled = errors.New("it made no progress for too long and was stopped")

// watch bounds work that has no useful total limit: the context it returns
// ends with errStalled once no byte has passed through the reader or writer
// wrapped with moved for m.Stall. A slow large dump goes on; one stuck on a
// locked table or a dead bucket does not hold its slot.
func (m *Manager) watch(ctx context.Context, limit time.Duration) (_ context.Context, moved func(), stop func()) {
	stall := m.Stall
	if stall == 0 {
		stall = defaultStall
	}
	ctx, cancel := context.WithCancelCause(ctx)
	ctx, stopLimit := context.WithTimeoutCause(ctx, limit, fmt.Errorf("it took longer than %v and was stopped", limit))
	var last atomic.Int64
	moved = func() { last.Store(time.Now().UnixNano()) }
	moved()
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(max(stall/10, time.Millisecond))
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				if time.Since(time.Unix(0, last.Load())) > stall {
					cancel(errStalled)
					return
				}
			}
		}
	}()
	return ctx, moved, func() {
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
	moved func()
}

func (r movingReader) Read(p []byte) (int, error) {
	r.moved()
	return r.Reader.Read(p)
}

type movingReadSeeker struct {
	io.ReadSeeker
	moved func()
}

func (r movingReadSeeker) Read(p []byte) (int, error) {
	r.moved()
	return r.ReadSeeker.Read(p)
}

type movingWriter struct {
	io.Writer
	moved func()
}

func (w movingWriter) Write(p []byte) (int, error) {
	w.moved()
	return w.Writer.Write(p)
}

// reserve is what backups and restores leave free for everything else on the
// disk, the databases above all.
const reserve = 1 << 30

// room fails unless need bytes and the reserve are free in the data directory.
// ponytail: an estimate made once, and Docker's volumes are assumed to be on
// the same disk; a run that fills the disk anyway fails and is cleaned up.
func (m *Manager) room(need int64) error {
	free := m.Free
	if free == nil {
		free = freeBytes
	}
	got, err := free(m.DataDir)
	if err != nil {
		return fmt.Errorf("free disk space: %w", err)
	}
	if want := uint64(max(need, 0)) + reserve; got < want { //nolint:gosec // G115: not negative
		return fmt.Errorf("not enough free disk space: %d MiB, needs %d MiB", got>>20, want>>20)
	}
	return nil
}

func freeBytes(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil //nolint:gosec,unconvert // G115: the types differ by OS, and neither is negative
}
