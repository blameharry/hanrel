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
	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/store"
)

// disk gives e a disk with a floor of 100 bytes and returns its free space.
func (e env) disk(free uint64) *atomic.Uint64 {
	var n atomic.Uint64
	n.Store(free)
	e.d.DiskFloor, e.d.DiskFree = 100, func() (DiskSpace, error) { return DiskSpace{Free: n.Load()}, nil }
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
	e.d.DiskFree = func() (DiskSpace, error) { return DiskSpace{}, errors.New("no such device") }
	if _, err := e.d.Deploy(context.Background(), e.p.ID, "main"); err == nil {
		t.Fatal("deployed on a disk that cannot be read")
	}
}

// The writing stops first, whoever does it: every awake preview is frozen at
// once, workers too, before any container is removed for its space. Then the ones
// that wrote the most go, until there is enough, and the rest resume as they
// were. Production is never touched.
func TestLowDiskStopsPreviews(t *testing.T) {
	e := setup(t)
	free := e.disk(1000)
	prod := deployOK(t, e)
	deps := map[string]store.Deploy{}
	host := func(b string) string { return PreviewHost(must(PreviewLabel("app", b)), "example.test") }
	add := func(b string) {
		deps[b] = previewOK(t, e, PreviewDeploy{Preview: store.Preview{Branch: b}, SHA: sha("a")})
	}
	const mb = 1 << 20
	sizes := map[string]int64{containerName(prod): 9000 * mb}
	for i := range 9 { // sleepers, each slow to stop
		b := "sleeper" + string(rune('a'+i))
		add(b)
		sizes[containerName(deps[b])] = int64(i+1) * mb
	}
	sizes[containerName(deps["sleepera"])] = 10 // next to nothing
	e.idle(6 * time.Minute)
	add("writer")
	add("bystander")
	sizes[containerName(deps["writer"])] = 500 * mb
	e.r.SetSizes(sizes)
	id := func(b string) string { return status(t, e, deps[b].ID).ContainerID }
	e.r.SetHalt(func(name string, grace time.Duration) error {
		if grace != 0 {
			t.Errorf("%s has %v to go on writing", name, grace)
		}
		return nil
	})
	e.r.Calls() // from here on
	free.Store(50)
	e.d.DiskFree = func() (DiskSpace, error) {
		if id("writer") == "" { // enough comes back with what it wrote
			return DiskSpace{Free: 1000}, nil
		}
		return DiskSpace{Free: free.Load()}, nil
	}
	e.d.CheckDisk(context.Background())
	calls := e.r.Calls()
	halted := func(c string) bool { return strings.HasPrefix(c, "halt ") }
	if p, h := slices.Index(calls, "pause "+containerName(deps["writer"])), slices.IndexFunc(calls, halted); p < 0 || h < p || id("writer") != "" {
		t.Fatalf("the writer goes on while others are stopped: %v", calls)
	}
	gone := 0
	for b := range deps {
		if id(b) == "" {
			gone++
		}
	}
	if gone != reclaimBatch || id("sleepera") == "" || id("bystander") == "" {
		t.Fatalf("%d containers removed, want the largest %d", gone, reclaimBatch)
	}
	if served(t, e.d.Router, e.host) != containerName(prod) || status(t, e, prod.ID).ContainerID != prod.ContainerID {
		t.Fatal("production was touched")
	}
	if got := served(t, e.d.Router, host("bystander")); got != containerName(deps["bystander"]) || id("bystander") != deps["bystander"].ContainerID {
		t.Fatalf("one that only had to pause serves %q, in another container", got)
	}

	// While it stays low no preview wakes, paused or not. What is left with
	// something to give goes; the one that wrote nothing keeps its container.
	e.d.DiskFree = func() (DiskSpace, error) { return DiskSpace{Free: free.Load()}, nil }
	e.d.CheckDisk(context.Background())
	for _, b := range []string{"writer", "bystander"} { // one removed, one paused
		for range 2 { // the one that asks for the wake, and the next
			if code, body := fetch(e.d.Router, host(b)); code != http.StatusServiceUnavailable || !strings.Contains(body, "low on disk space") {
				t.Fatalf("%s on a low disk: %d %q", b, code, body)
			}
		}
	}
	for b := range deps {
		if small := b == "sleepera" || b == "bystander"; (id(b) != "") != small {
			t.Errorf("%s: container %q", b, id(b))
		}
	}
	if e.r.PausedHits() != 0 {
		t.Error("a request reached a paused container")
	}
	free.Store(1000)
	e.d.CheckDisk(context.Background())
	for _, b := range []string{"sleeperb", "sleepera"} { // the others were refused a moment ago
		if got := served(t, e.d.Router, host(b)); got != containerName(deps[b]) {
			t.Fatalf("%s after it: %q", b, got)
		}
	}
}

// Free inodes count like free bytes, and then it is not the size that says who
// used them.
func TestFewInodesAreALowDisk(t *testing.T) {
	e := setup(t)
	deployOK(t, e)
	pv, _ := e.preview(t, "a")
	e.d.DiskFloor = 100
	left := DiskSpace{Free: 1 << 40, Inodes: 100, InodesTotal: 1000}
	e.d.DiskFree = func() (DiskSpace, error) { return left, nil }
	if e.d.DiskLow() {
		t.Fatal("a tenth is enough")
	}
	left.Inodes = 99
	e.d.CheckDisk(context.Background())
	s, _ := e.d.Disk()
	if !s.Low || !strings.Contains(s.Detail, "9% of its inodes") || status(t, e, pv.ID).ContainerID != "" {
		t.Fatalf("%+v, container %q", s, status(t, e, pv.ID).ContainerID)
	}
	left.Inodes = 119
	if !e.d.DiskLow() {
		t.Fatal("over right above the floor")
	}
	left.Inodes = 120
	if e.d.DiskLow() {
		t.Fatal("never over")
	}
	left.InodesTotal, left.Inodes = 0, 0 // btrfs
	if e.d.DiskLow() {
		t.Fatal("a file system without inodes counts as full")
	}
}

// What a preview wrote to its disk stays when it is stopped, so the box owner is
// told whose it is.
func TestLowDiskNamesTheLargest(t *testing.T) {
	e := setup(t)
	deployOK(t, e)
	a, _ := e.preview(t, "a")
	b := previewOK(t, e, PreviewDeploy{Preview: store.Preview{Branch: "small"}, SHA: sha("b")})
	disk := func(d store.Deploy) string { return diskPrefix + d.ServiceID + "-" + d.PreviewID }
	for i, d := range []store.Deploy{a, b} {
		if _, err := e.r.Run(context.Background(), runtime.RunSpec{Name: "v" + string(rune('0'+i)), Volume: &runtime.Volume{Name: disk(d), Path: "/data"}}); err != nil {
			t.Fatal(err)
		}
	}
	e.r.SetVolumeSizes(map[string]int64{disk(a): 40 << 30, disk(b): 10 << 20, diskPrefix + a.ServiceID: 90 << 30})
	free := e.disk(50)
	e.d.CheckDisk(context.Background())
	want := `project app, preview app-git-feat: 40.0 GiB, 40.0 GiB of it on a disk`
	detail := func() string { s, _ := e.d.Disk(); return hogsText(s.Previews) }
	waitUntil(t, "the largest preview to be named", func() bool { return strings.Contains(detail(), want) })
	if s, _ := e.d.Disk(); len(s.Previews) != 1 || s.Previews[0].Preview != "app-git-feat" || s.Previews[0].Bytes != 40<<30 {
		t.Fatalf("%+v", s.Previews)
	}
	if strings.Contains(detail(), "small") || strings.Contains(detail(), "90.0") {
		t.Fatalf("names more than that: %s", detail())
	}
	free.Store(1000)
	if s, _ := e.d.Disk(); s.Low || s.Detail != "" || s.Previews != nil {
		t.Fatalf("%+v", s)
	}
	free.Store(50)
	if strings.Contains(detail(), want) {
		t.Fatal("an old answer is shown the next time")
	}
	e.d.WaitDrains()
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
	free := func() (DiskSpace, error) {
		var st syscall.Statfs_t
		err := syscall.Statfs(small, &st)
		return DiskSpace{Free: uint64(st.Bavail) * uint64(st.Bsize)}, err //nolint:gosec,unconvert // G115: neither is negative
	}
	if s, err := free(); err != nil || s.Free > 200<<20 || s.Free < 48<<20 {
		t.Fatalf("%s has %d bytes free (%v), want 48 to 200 MiB", small, s.Free, err)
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
			full, written := false, int64(0)
			state := func() string { // as Docker has it: a frozen one writes nothing
				all, _ := e.r.Containers(context.Background())
				i := slices.IndexFunc(all, func(c runtime.Found) bool { return c.ID == pv.ContainerID })
				if i < 0 {
					return "gone"
				}
				return all[i].State
			}
			for end := time.Now().Add(20 * time.Second); state() != "gone" && time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
				if state() != "running" {
					continue
				}
				n, err := f.Write(make([]byte, 1<<20))
				written += int64(n)
				e.r.SetSizes(map[string]int64{containerName(pv): written})
				if errors.Is(err, syscall.ENOSPC) {
					full = true
					if broke.Load() {
						break // SQLite has felt it: its log has room of its own for a while
					}
				}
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
		t.Logf("watched %v: disk full %v, %d failed writes to SQLite, %d MiB free after", watched, full, failed, least.Free>>20)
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
	e.r.SetSizes(map[string]int64{containerName(deps[0]): 1 << 30})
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
	passed := func() {
		g := e.d.group(k)
		g.mu.Lock()
		g.diskNext = time.Now().Add(-time.Second)
		g.mu.Unlock()
	}
	passed()
	fill() // right away again: twice as long
	look(9*time.Minute, 0)
	look(11*time.Minute, len(deps))
	passed()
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

// A preview's deploy that is cancelled may take minutes to stop, and so may a
// cron run: their containers are killed at once. Production's are not.
func TestLowDiskKillsWhatItCancels(t *testing.T) {
	e := setup(t)
	free := e.disk(1000)
	deployOK(t, e)
	e.r.JobBlock = make(chan struct{})
	defer close(e.r.JobBlock)
	hanging := e.hang(func(string) bool { return true })
	pdep, err := e.d.PreparePreview(context.Background(), e.p.ID, PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: sha("a")})
	if err != nil {
		t.Fatal(err)
	}
	prod, err := e.d.Prepare(e.p.ID, "main")
	if err != nil {
		t.Fatal(err)
	}
	out := make(chan store.Deploy, 2)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	for _, dep := range []store.Deploy{pdep[0], prod} {
		go func() { dep, _ := e.d.Execute(ctx, dep); out <- dep }()
	}
	waitUntil(t, "both to wait for their health check", func() bool { return hanging() == 2 })
	e.r.Calls()
	free.Store(60)
	// As the look finds them: the cancelled deploy has not stopped anything yet.
	e.d.killCancelled(ctx)
	if calls := e.r.Calls(); !slices.Equal(calls, []string{"halt " + containerName(pdep[0])}) {
		t.Fatalf("%v", calls)
	}
	e.d.CheckDisk(ctx)
	if got := <-out; got.PreviewID == "" || got.Error != ErrDiskLow.Error() {
		t.Fatalf("%+v", got)
	}
	if hanging() != 1 {
		t.Fatal("production's deploy was cancelled above half the floor")
	}
	stop()
	<-out
}

// A preview with a disk is down while a new deploy takes that over. Cut off then
// for the disk, it goes back to the version it had, for the next visitor once
// there is space, and its worker by itself.
func TestCutOffDeployWithADisk(t *testing.T) {
	e := setup(t)
	free := e.disk(1000)
	deployOK(t, e)
	web, err := e.d.Store.PrimaryService(e.p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.d.Store.SetServiceConfig(web, store.ServiceConfig{DiskPath: "/data"}); err != nil {
		t.Fatal(err)
	}
	e.typed(t, "jobs", store.TypeWorker, store.ServiceConfig{DiskPath: "/data"})
	first := e.previewStack(t, "feat", "a")
	host := PreviewHost(must(PreviewLabel("app", "feat")), "example.test")
	if served(t, e.d.Router, host) == "" {
		t.Fatal("not served at first")
	}
	next, err := e.d.PreparePreview(context.Background(), e.p.ID, PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: sha("b")})
	if err != nil {
		t.Fatal(err)
	}
	for _, dep := range next {
		hanging := e.hang(func(name string) bool { return strings.HasSuffix(name, dep.ID) })
		done := make(chan store.Deploy, 1)
		up := len(e.r.Specs())
		go func() { dep, _ := e.d.Execute(context.Background(), dep); done <- dep }()
		waitUntil(t, "the new container", func() bool { return len(e.r.Specs()) > up || hanging() > 0 })
		free.Store(50)
		e.d.CheckDisk(context.Background())
		got := <-done
		if got.Status == "failed" && got.Error != ErrDiskLow.Error() {
			t.Fatalf("%+v", got)
		}
		e.r.SetHealth(nil)
		e.d.CheckDisk(context.Background())
		if code, body := fetch(e.d.Router, host); code != http.StatusServiceUnavailable || !strings.Contains(body, "low on disk space") {
			t.Fatalf("while it is low: %d %q", code, body)
		}
		free.Store(1000)
		e.d.DiskLow()
	}
	if err := e.d.sleepGroup(context.Background(), groupKey{projectID: e.p.ID, previewID: first[0].PreviewID}, time.Now().Add(6*time.Minute)); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the version it had", func() bool {
		up := 0
		for _, x := range append(slices.Clone(first), next...) {
			if x := status(t, e, x.ID); x.Status == "live" && slices.Contains(e.r.Running(), x.ContainerID) {
				up++
			}
		}
		return up == len(first)
	})
	waitUntil(t, "its host", func() bool { return served(t, e.d.Router, host) != "" })
	if e.r.SharedDisk() {
		t.Fatal("two containers had one disk")
	}
}
