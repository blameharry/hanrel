package deploy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/build"
	"github.com/blameharry/hanrel/internal/proxy"
	"github.com/blameharry/hanrel/internal/store"
)

// disk gives e a disk with a floor of 100 bytes and returns its free space.
func (e env) disk(free uint64) *atomic.Uint64 {
	var n atomic.Uint64
	n.Store(free)
	e.d.DiskFloor, e.d.DiskFree = 100, func() (uint64, error) { return n.Load(), nil }
	return &n
}

func TestLowDiskRefusesBuilds(t *testing.T) {
	e := setup(t)
	free := e.disk(100)
	d1 := deployOK(t, e)
	d2 := deployOK(t, e)
	free.Store(99)
	builds := len(e.b.Requests())
	dep, err := e.d.Deploy(context.Background(), e.p.ID, "main")
	if err == nil || dep.Status != "failed" || dep.Error != ErrDiskLow.Error() || len(e.b.Requests()) != builds {
		t.Fatalf("%+v %v", dep, err)
	}
	if served(t, e.d.Router, e.host) != containerName(d2) {
		t.Fatal("production is not served")
	}
	// A rollback writes nothing: it is how to get out of a bad deploy.
	if _, err := e.d.Rollback(context.Background(), d1.ID); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	// It ends a fifth above the floor, not at it.
	free.Store(110)
	if _, err := e.d.Deploy(context.Background(), e.p.ID, "main"); err == nil {
		t.Fatal("deployed right above the floor")
	}
	free.Store(120)
	deployOK(t, e)
	e.d.DiskFree = func() (uint64, error) { return 0, errors.New("no such device") }
	if _, err := e.d.Deploy(context.Background(), e.p.ID, "main"); err == nil {
		t.Fatal("deployed on a disk that cannot be read")
	}
}

// Previews stop until there is enough: the ones that sleep first, then those
// that wrote the most. Their containers go, for the space. Production stays.
func TestLowDiskStopsPreviews(t *testing.T) {
	e := setup(t)
	free := e.disk(1000)
	prod := deployOK(t, e)
	deps := map[string]store.Deploy{}
	host := func(b string) string { return PreviewHost(must(PreviewLabel("app", b)), "example.test") }
	add := func(b string) {
		deps[b] = previewOK(t, e, PreviewDeploy{Preview: store.Preview{Branch: b}, SHA: sha("a")})
	}
	add("halted")
	e.idle(6 * time.Minute)
	e.idle(time.Hour)
	add("paused")
	e.idle(6 * time.Minute)
	for _, b := range []string{"small", "s2", "s3", "s4", "large"} {
		add(b)
	}
	e.r.SetSizes(map[string]int64{containerName(deps["large"]): 500, containerName(prod): 9000, containerName(deps["small"]): 5})
	has := func(b string) bool { return status(t, e, deps[b].ID).ContainerID != "" }

	free.Store(50)
	var order []string
	e.d.DiskFree = func() (uint64, error) {
		n := 0
		for b := range deps {
			if !has(b) {
				n++
				if !slices.Contains(order, b) {
					order = append(order, b)
				}
			}
		}
		if n >= reclaimBatch {
			return 120, nil
		}
		return free.Load(), nil
	}
	e.d.CheckDisk(context.Background())
	slices.Sort(order)
	if len(order) != reclaimBatch || !slices.Contains(order, "halted") || !slices.Contains(order, "paused") || !slices.Contains(order, "large") {
		t.Fatalf("stopped %v, want those that sleep, the largest, and one more", order)
	}
	if served(t, e.d.Router, e.host) != containerName(prod) || status(t, e, prod.ID).ContainerID != prod.ContainerID {
		t.Fatal("production was touched")
	}

	// While it is low no preview wakes; then the next visitor wakes it.
	e.d.DiskFree = func() (uint64, error) { return free.Load(), nil }
	if code, _ := fetch(e.d.Router, host("large")); code != http.StatusServiceUnavailable || has("large") {
		t.Fatalf("woke on a low disk: %d", code)
	}
	e.d.CheckDisk(context.Background())
	for b := range deps {
		if has(b) {
			t.Errorf("%s still has a container", b)
		}
	}
	free.Store(1000)
	e.d.CheckDisk(context.Background())
	if got := served(t, e.d.Router, host("small")); got != containerName(deps["small"]) {
		t.Fatalf("after it: %q", got)
	}
}

// A preview's build is cancelled at the floor, production's at half of it.
func TestLowDiskCancelsBuilds(t *testing.T) {
	e := setup(t)
	free := e.disk(1000)
	block := func(ctx context.Context, _ build.Request) (build.Result, error) {
		<-ctx.Done()
		return build.Result{}, ctx.Err()
	}
	started := make(chan struct{}, 2)
	e.d.Builder = blockingBuilder{Builder: e.d.Builder, build: func(ctx context.Context, r build.Request) (build.Result, error) {
		started <- struct{}{}
		return block(ctx, r)
	}}
	run := func(dep store.Deploy) chan store.Deploy {
		out := make(chan store.Deploy, 1)
		go func() {
			dep, _ := e.d.Execute(context.Background(), dep)
			out <- dep
		}()
		<-started
		return out
	}
	pdep, err := e.d.PreparePreview(context.Background(), e.p.ID, PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: sha("a")})
	if err != nil {
		t.Fatal(err)
	}
	dep, err := e.d.Prepare(e.p.ID, "main")
	if err != nil {
		t.Fatal(err)
	}
	preview, production := run(pdep[0]), run(dep)
	free.Store(60)
	e.d.CheckDisk(context.Background())
	if got := <-preview; got.Error != ErrDiskLow.Error() || status(t, e, got.ID).Error != ErrDiskLow.Error() {
		t.Fatalf("preview: %+v", got)
	}
	select {
	case got := <-production:
		t.Fatalf("production's build ended: %+v", got)
	case <-time.After(50 * time.Millisecond):
	}
	free.Store(49)
	e.d.CheckDisk(context.Background())
	if got := <-production; got.Status != "failed" || got.Error != ErrDiskLow.Error() {
		t.Fatalf("production: %+v", got)
	}
}

type blockingBuilder struct {
	Builder
	build func(context.Context, build.Request) (build.Result, error)
}

func (b blockingBuilder) Build(ctx context.Context, r build.Request) (build.Result, error) {
	return b.build(ctx, r)
}

func TestBuildLogsAreBounded(t *testing.T) {
	e := setup(t)
	e.d.Builder = blockingBuilder{Builder: e.d.Builder, build: func(ctx context.Context, r build.Request) (build.Result, error) {
		line := strings.Repeat("x", 1<<20-1) + "\n"
		for range 11 {
			if _, err := io.WriteString(r.Log, line); err != nil {
				t.Error(err)
			}
		}
		return build.Result{Image: r.ImageTag, Commit: sha("a")}, nil
	}}
	first := deployOK(t, e)
	b, err := os.ReadFile(BuildLogPath(e.dataDir, first.ID))
	if err != nil || len(b) > maxBuildLog+100 || !strings.HasSuffix(string(b), "hanrel: log truncated\n") {
		t.Fatalf("%d bytes, %v", len(b), err)
	}
	e.d.Builder = e.b
	for range keepBuildLogs {
		deployOK(t, e)
	}
	logs, err := os.ReadDir(filepath.Join(e.dataDir, "logs"))
	if err != nil || len(logs) != keepBuildLogs {
		t.Fatalf("%d logs, %v", len(logs), err)
	}
	if _, err := os.Stat(BuildLogPath(e.dataDir, first.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the oldest: %v", err)
	}
}

// A preview writes until the disk is full, on a real small file system that
// also holds hanrel.db: HANREL_SMALL_DISK names one of about 64 MiB (CI mounts
// a tmpfs). With the watch, production is served and every write to SQLite
// works to the end. Without it, the same preview breaks SQLite.
func TestFullDisk(t *testing.T) {
	small := os.Getenv("HANREL_SMALL_DISK")
	if small == "" {
		t.Skip("HANREL_SMALL_DISK is not set")
	}
	free := func() (uint64, error) {
		var st syscall.Statfs_t
		err := syscall.Statfs(small, &st)
		return uint64(st.Bavail) * uint64(st.Bsize), err //nolint:gosec,unconvert // G115: neither is negative
	}
	if n, err := free(); err != nil || n > 200<<20 || n < 48<<20 {
		t.Fatalf("%s has %d bytes free (%v), want 48 to 200 MiB", small, n, err)
	}
	for _, watched := range []bool{true, false} {
		e := setup(t)
		dir, err := os.MkdirTemp(small, "hanrel")
		if err != nil {
			t.Fatal(err)
		}
		st, err := store.Open(filepath.Join(dir, "hanrel.db"))
		if err != nil {
			t.Fatal(err)
		}
		if e.p, err = st.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: "app", RepoURL: "https://example.com/app.git"}); err != nil {
			t.Fatal(err)
		}
		e.d.Store, e.d.DataDir, e.d.Router = st, dir, proxy.NewRouter()
		if watched {
			e.d.DiskFree, e.d.DiskFloor = free, 24<<20
		}
		prod := deployOK(t, e)
		pv, _ := e.preview(t, "a")
		go e.d.RunDisk()

		// What the preview's container writes, about 10 MiB a second, for as
		// long as it runs. It is gone with the container.
		wrote := make(chan bool, 1)
		var broke atomic.Bool
		go func() {
			layer := filepath.Join(dir, "layer")
			defer func() { _ = os.Remove(layer) }() //nolint:gosec // G703: the test's own directory
			f, err := os.Create(layer)              //nolint:gosec // G304: the test's own directory
			if err != nil {
				t.Error(err)
				return
			}
			defer func() { _ = f.Close() }()
			full := false
			for end := time.Now().Add(20 * time.Second); slices.Contains(e.r.Running(), pv.ContainerID) && time.Now().Before(end); {
				if _, err := f.Write(make([]byte, 1<<20)); errors.Is(err, syscall.ENOSPC) {
					full = true
					if broke.Load() {
						break // SQLite has felt it: its log has room of its own for a while
					}
				}
				time.Sleep(100 * time.Millisecond)
			}
			wrote <- full
		}()
		failed := 0
		full := false
	writing:
		for {
			select {
			case full = <-wrote:
				break writing
			case <-time.After(10 * time.Millisecond):
				if err := st.AuditAll([]store.AuditEntry{{TeamID: store.DefaultTeam, Actor: "test", Action: "test", Target: strings.Repeat("x", 4000)}}); err != nil {
					failed++
					broke.Store(true)
				}
				if served(t, e.d.Router, e.host) != containerName(prod) {
					t.Error("production is not served")
				}
			}
		}
		e.d.WaitDrains()
		least, _ := free()
		t.Logf("watched %v: disk full %v, %d failed writes to SQLite, %d MiB free after", watched, full, failed, least>>20)
		if watched && (full || failed > 0 || status(t, e, pv.ID).ContainerID != "") {
			t.Error("the preview filled the disk")
		}
		if !watched && failed == 0 {
			t.Error("without the watch nothing broke, so this proves nothing")
		}
		_ = st.Close()
		if err := os.RemoveAll(dir); err != nil { //nolint:gosec // G703: MkdirTemp made it
			t.Fatal(err)
		}
	}
}

// A preview whose worker fills the disk gets its space back when it is stopped,
// so space alone must not bring it back at once, over and over.
func TestLowDiskDoesNotLoop(t *testing.T) {
	e := setup(t)
	free := e.disk(1000)
	deployOK(t, e)
	e.typed(t, "jobs", store.TypeWorker, store.ServiceConfig{})
	deps := e.previewStack(t, "feat", "a")
	host := PreviewHost(must(PreviewLabel("app", "feat")), "example.test")
	k := groupKey{projectID: e.p.ID, previewID: deps[0].PreviewID}
	up := func() (n int) {
		for _, x := range deps {
			if status(t, e, x.ID).ContainerID != "" {
				n++
			}
		}
		return n
	}
	fill := func() {
		t.Helper()
		free.Store(50)
		e.d.CheckDisk(context.Background())
		free.Store(1000)
		if up() != 0 {
			t.Fatal("not stopped")
		}
	}
	look := func(after time.Duration, want int) {
		t.Helper()
		if err := e.d.sleepGroup(context.Background(), k, time.Now().Add(after)); err != nil {
			t.Fatal(err)
		}
		if want == 0 {
			time.Sleep(100 * time.Millisecond) // a wake goes on in the background
		}
		for end := time.Now().Add(2 * time.Second); up() != want && time.Now().Before(end) && want > 0; time.Sleep(5 * time.Millisecond) {
		}
		if n := up(); n != want {
			t.Fatalf("after %v: %d containers, want %d", after, n, want)
		}
		g := e.d.group(k)
		g.mu.Lock()   // the wake is over
		g.mu.Unlock() //nolint:staticcheck // only waiting for it
	}
	fill()
	look(4*time.Minute, 0)
	look(6*time.Minute, len(deps))
	fill() // right away again: twice as long
	look(9*time.Minute, 0)
	look(11*time.Minute, len(deps))
	fill()
	look(19*time.Minute, 0)
	// A visitor does not wait for that.
	if code, _ := fetch(e.d.Router, host); code != http.StatusOK {
		t.Fatalf("a visitor gets %d", code)
	}

	g, now := &group{}, time.Now()
	for range 10 {
		g.holdBack(now)
		now = g.diskNext
	}
	if g.diskWait != diskBackMost {
		t.Fatalf("waits %v at most", g.diskWait)
	}
	g.holdBack(g.diskNext.Add(diskBackMost)) // it lasted
	if g.diskWait != diskBack {
		t.Fatalf("after a good run it waits %v", g.diskWait)
	}
}
