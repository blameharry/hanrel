package alerts

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/proxy"
	"github.com/blameharry/hanrel/internal/store"
)

// records is what the deployer would say.
type records struct {
	trouble map[string]string
	resting map[string]string
	low     bool
}

func (r *records) Trouble(id string) *deploy.Unwell {
	if why := r.trouble[id]; why != "" {
		return &deploy.Unwell{At: time.Now(), Reason: why}
	}
	return nil
}
func (r *records) Resting(id string) string { return r.resting[id] }
func (r *records) Disk() (deploy.DiskStatus, bool) {
	return deploy.DiskStatus{Low: r.low, Detail: "This server has 1.0 GiB of disk space left."}, true
}

type env struct {
	t    *testing.T
	m    *Manager
	st   *store.Store
	rec  *records
	p    store.Project
	svc  store.Service
	by   store.Actor
	now  time.Time
	srv  *httptest.Server
	mu   sync.Mutex
	got  []string // texts, with the path they came to
	code int
}

func setup(t *testing.T) *env {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "hanrel.db"))
	must(t, err)
	t.Cleanup(func() { _ = st.Close() })
	e := &env{t: t, st: st, rec: &records{trouble: map[string]string{}, resting: map[string]string{}}, now: time.Now(), code: 204}
	e.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Text string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.code == 204 {
			e.got = append(e.got, r.URL.Path+" "+in.Text)
		}
		w.WriteHeader(e.code)
	}))
	t.Cleanup(e.srv.Close)
	e.m = &Manager{Store: st, Key: make([]byte, 32), Records: e.rec, DashboardURL: "https://api.example.test", Born: e.now.Add(-time.Hour)}
	e.m.HTTP = e.toServer()
	e.p, err = st.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: "shop", RepoURL: "https://github.com/a/b"})
	must(t, err)
	all, err := st.ListServices(e.p.ID)
	must(t, err)
	e.svc = all[0]
	e.by = e.owner(store.DefaultTeam)
	return e
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// toServer is a client whose every connection ends at the fake server.
func (e *env) toServer() *http.Client {
	c := e.srv.Client()
	c.Transport.(*http.Transport).DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", e.srv.Listener.Addr().String())
	}
	c.Transport.(*http.Transport).TLSClientConfig.InsecureSkipVerify = true //nolint:gosec // G402: the test's own server
	return c
}

func (e *env) owner(team string) store.Actor {
	e.t.Helper()
	_, tok, err := e.st.CreateToken(store.Token{TeamID: team, Actions: []string{store.AdminAction}})
	must(e.t, err)
	return store.Actor{TokenID: tok.ID, TeamID: team, Role: store.RoleOwner}
}

func (e *env) hook(by store.Actor, path string, kinds ...string) store.Webhook {
	e.t.Helper()
	w, _, err := e.st.SaveWebhook(by, e.m.Key, store.Webhook{Name: "x", Format: JSON, Host: "hooks.example.test", Kinds: kinds}, "https://hooks.example.test"+path)
	must(e.t, err)
	e.now = time.Now().Add(time.Millisecond)
	return w
}

// deploy records a finished deploy of the project's service.
func (e *env) deploy(status, why string) store.Deploy {
	e.t.Helper()
	d, err := e.st.CreateServiceDeploy(e.svc, store.Deploy{Ref: "main"})
	must(e.t, err)
	if status == "live" {
		if old, err := e.st.LiveSlotDeploy(e.svc.ID, ""); err == nil {
			old.Status = "superseded"
			must(e.t, e.st.UpdateDeploy(old))
		}
	}
	d.Status, d.Error, d.ContainerID = status, why, "c"
	must(e.t, e.st.UpdateDeploy(d))
	return d
}

func (e *env) crash(d store.Deploy, n int) {
	e.t.Helper()
	ok, err := e.st.RecordRestarts(d.ID, "c", store.Restarts{Count: n, At: e.now, Reason: "the app exited with code 1"})
	if err != nil || !ok {
		e.t.Fatalf("record: %v %v", ok, err)
	}
}

// look goes on by d, looks, and returns the messages that arrived.
func (e *env) look(d time.Duration) []string {
	e.t.Helper()
	e.now = e.now.Add(d)
	must(e.t, e.m.look(context.Background(), e.now))
	e.m.wg.Wait()
	e.mu.Lock()
	defer e.mu.Unlock()
	got := e.got
	e.got = nil
	return got
}

// want looks after d and wants one message with each of parts, or with none at
// all no message.
func (e *env) want(d time.Duration, parts ...string) {
	e.t.Helper()
	got := e.look(d)
	if len(parts) == 0 {
		if len(got) != 0 {
			e.t.Fatalf("messages: %q, want none", got)
		}
		return
	}
	if len(got) != 1 {
		e.t.Fatalf("messages: %q, want one with %q", got, parts)
	}
	for _, p := range parts {
		if !strings.Contains(got[0], p) {
			e.t.Fatalf("message %q does not have %q", got[0], p)
		}
	}
}

func TestFailedDeploys(t *testing.T) {
	t.Parallel()
	e := setup(t)
	e.hook(e.by, "/a", Kinds...)
	e.want(0)
	e.deploy("failed", "the app exited with code 3")
	e.now = time.Now()
	e.want(0, "Deploy failed: shop / web", "the app exited with code 3. No version of it is live, so nothing serves now.", "https://api.example.test/projects/shop/deploys/d_")
	e.want(48 * time.Hour) // it is over: no reminder
	e.now = time.Now()
	live := e.deploy("live", "")
	e.now = time.Now()
	e.want(0, "Fine again: shop / web")
	e.deploy("failed", "superseded by abc")
	e.deploy("failed", "cancelled: hanrel is shutting down")
	e.now = time.Now()
	e.want(0)
	e.deploy("failed", "build: no")
	e.now = time.Now()
	e.want(0, "The version before it is still live.")
	e.deploy("failed", "build: again") // every one that people make is told
	e.now = time.Now()
	e.want(0, "build: again")
	next, err := e.st.CreateServiceDeploy(e.svc, store.Deploy{Ref: "main"})
	must(t, err)
	e.want(0) // being built
	next.Status = "live"
	live.Status = "superseded"
	must(t, e.st.UpdateDeploy(live))
	must(t, e.st.UpdateDeploy(next))
	e.want(0, "Fine again")
}

func TestCrashLoopIsOneMessage(t *testing.T) {
	t.Parallel()
	e := setup(t)
	d := e.deploy("live", "")
	e.hook(e.by, "/a", Kinds...)
	e.want(0)
	e.crash(d, 1)
	e.want(0, "App crashed: shop / web", "the app exited with code 1.")
	for range 5*60 + 58 { // every minute for almost six hours
		e.now = e.now.Add(time.Minute)
		e.crash(d, 1)
		e.want(0)
	}
	e.now = e.now.Add(3 * time.Minute)
	e.crash(d, 1)
	e.want(0, "Still: App crashed", "360 times so far")
	// A restart of hanrel, or a second Manager, knows all of it.
	m := &Manager{Store: e.st, Key: e.m.Key, Records: e.rec, HTTP: e.m.HTTP, Born: e.now.Add(-time.Minute)}
	e.m = m
	e.want(time.Minute)
	e.want(calm, "Fine again: shop / web")
	e.want(time.Minute)

	// It comes and goes every 25 minutes: that ends up as one problem.
	n := 0
	for range 40 {
		e.now = e.now.Add(25 * time.Minute)
		e.crash(d, 1)
		n += len(e.look(0))
		for range 24 {
			n += len(e.look(time.Minute))
		}
	}
	if n > 6 {
		t.Errorf("%d messages for an app that crashes every 25 minutes", n)
	}
}

func TestTroubleGoesOn(t *testing.T) {
	t.Parallel()
	e := setup(t)
	d := e.deploy("live", "")
	e.hook(e.by, "/a", Kinds...)
	e.rec.trouble[d.ID] = "nothing answered on port 3000"
	e.want(0, "App does not answer: shop / web", "nothing answered on port 3000.")
	e.crash(d, 2) // one problem, however it shows
	e.want(time.Minute)
	e.want(12 * time.Hour)
	e.want(12*time.Hour, "Still: App does not answer", "nothing answered on port 3000.")
	e.want(time.Hour)
	delete(e.rec.trouble, d.ID)
	e.want(0, "Fine again")

	e.rec.low = true
	e.want(0, "Server is low on disk space: this server", "/settings/box")
	e.rec.low = false
	e.want(0, "Fine again: this server")
}

// What is gone or meant to be off is not fine again, and says nothing.
func TestGoneIsNoRecovery(t *testing.T) {
	t.Parallel()
	e := setup(t)
	d := e.deploy("live", "")
	e.hook(e.by, "/a", Kinds...)
	e.rec.trouble[d.ID] = "down"
	e.want(0, "App does not answer")
	e.rec.resting[d.ID] = proxy.NapAsleep
	e.want(time.Minute)
	if all, _ := e.st.Alerts(); len(all) != 0 {
		t.Fatalf("left: %+v", all)
	}
	e.rec.resting[d.ID] = ""
	e.want(time.Minute, "App does not answer") // woken, and it is down again
	must(t, e.st.BeginDeleteProject(e.by, e.p.ID, true))
	e.want(time.Minute)
	if all, _ := e.st.Alerts(); len(all) != 0 {
		t.Fatalf("left: %+v", all)
	}
}

func TestStartOfHanrel(t *testing.T) {
	t.Parallel()
	e := setup(t)
	d := e.deploy("live", "")
	db, err := e.st.CreateDatabase(e.by, store.Database{ProjectID: e.p.ID, Name: "main", Engine: "postgres", Version: "17", Password: []byte("x")}, nil)
	must(t, err)
	must(t, e.st.SetDatabaseStatus(db.ID, store.DBAvailable, ""))
	e.hook(e.by, "/a", Kinds...)
	e.rec.trouble[d.ID] = "it was down before"
	e.want(0, "App does not answer")

	// hanrel starts again: it does not know yet that the app is down, and what
	// needs the database crashes until that is up.
	start := func() {
		e.m = &Manager{Store: e.st, Key: e.m.Key, Records: e.rec, HTTP: e.m.HTTP, Born: e.now, settled: map[bool]time.Time{false: e.now.Add(settle)}}
	}
	start()
	delete(e.rec.trouble, d.ID)
	must(t, e.st.SetDatabaseStatus(db.ID, store.DBFailed, "not up yet"))
	e.want(time.Second)
	e.crash(d, 3)
	e.want(time.Second)
	must(t, e.st.SetDatabaseStatus(db.ID, store.DBAvailable, ""))
	e.rec.trouble[d.ID] = "it was down before"
	e.want(settle) // known and told
	delete(e.rec.trouble, d.ID)
	e.want(calm, "Fine again")

	start()
	e.now = e.now.Add(time.Second)
	e.crash(d, 3)
	e.want(time.Second)
	e.want(settle) // the crashes of the start are none
	e.crash(d, 1)
	e.want(time.Second, "App crashed")
}

func TestBackupsAndCron(t *testing.T) {
	t.Parallel()
	e := setup(t)
	db, err := e.st.CreateDatabase(e.by, store.Database{ProjectID: e.p.ID, Name: "main", Engine: "postgres", Version: "17", Password: []byte("x")}, nil)
	must(t, err)
	must(t, e.st.SetDatabaseStatus(db.ID, store.DBAvailable, ""))
	e.hook(e.by, "/a", Kinds...)
	backup := func(kind, status, why string) store.Backup {
		t.Helper()
		b, err := e.st.CreateBackup(db, kind)
		must(t, err)
		b.Status, b.Error, b.Local = status, why, status == store.BackupDone
		must(t, e.st.FinishBackup(b))
		e.now = time.Now()
		return b
	}
	backup(store.BackupManual, store.BackupFailed, "somebody watches it")
	e.want(0)
	backup(store.BackupScheduled, store.BackupFailed, "exit code 1")
	e.want(0, "Backup failed: shop / main", "exit code 1.", "/projects/shop/databases/main")
	backup(store.BackupScheduled, store.BackupFailed, "exit code 1") // the next try
	e.want(0)
	must(t, e.st.SetBackupTarget(e.by, e.m.Key, store.BackupTarget{ProjectID: e.p.ID, Endpoint: "https://s3.example.test"}, "not-a-secret"))
	b := backup(store.BackupScheduled, store.BackupDone, "")
	e.want(0) // not copied yet
	must(t, e.st.RecordCopy(b.ID, "", "the copy to the bucket failed: 403"))
	e.want(0)
	must(t, e.st.RecordCopy(b.ID, "https://s3.example.test/x", ""))
	e.want(0, "Fine again: shop / main")
	b = backup(store.BackupScheduled, store.BackupDone, "")
	must(t, e.st.RecordCopy(b.ID, "", "the copy to the bucket failed: 403"))
	e.want(0, "Backup was not copied to the bucket", "the copy to the bucket failed: 403.")
	must(t, e.st.DeleteBackupTarget(e.by, e.p.ID)) // not wanted any more: no recovery
	e.want(0)

	cron, err := e.st.CreateService(store.Service{ProjectID: e.p.ID, Name: "nightly", Type: store.TypeCron, Config: store.ServiceConfig{Schedule: "0 0 * * *"}})
	must(t, err)
	e.svc = cron
	d := e.deploy("live", "")
	run := func(status, why string) {
		t.Helper()
		r, err := e.st.CreateRun(d, "schedule")
		must(t, err)
		e.want(0) // while it runs
		r.Status, r.Error = status, why
		_, err = e.st.FinishRun(r)
		must(t, err)
		e.now = time.Now()
	}
	run(store.RunFailed, "exit code 2")
	e.want(0, "Cron run failed: shop / nightly", "exit code 2.", "/runs/r_")
	run(store.RunFailed, "exit code 2")
	e.want(0)
	run(store.RunSucceeded, "")
	e.want(0, "Fine again: shop / nightly")
}

func TestDatabaseCrash(t *testing.T) {
	t.Parallel()
	e := setup(t)
	db, err := e.st.CreateDatabase(e.by, store.Database{ProjectID: e.p.ID, Name: "main", Engine: "postgres", Version: "17", Password: []byte("x")}, nil)
	must(t, err)
	must(t, e.st.SetDatabaseStatus(db.ID, store.DBAvailable, ""))
	e.hook(e.by, "/a", Kinds...)
	must(t, e.st.RecordDatabaseRestarts(db.ID, store.Restarts{Count: 1, At: e.now, Reason: "the database used all of its 256 MB of memory and was ended"}))
	e.want(0, "Database crashed: shop / main", "256 MB")
	must(t, e.st.SetDatabaseStatus(db.ID, store.DBFailed, "it did not start"))
	e.want(time.Minute)
	must(t, e.st.SetDatabaseStatus(db.ID, store.DBAvailable, ""))
	e.want(calm, "Fine again: shop / main")
}

func TestNewWebhookGetsNoOldNews(t *testing.T) {
	t.Parallel()
	e := setup(t)
	e.deploy("failed", "old")
	e.now = time.Now()
	e.want(0)
	w, open, err := e.st.SaveWebhook(e.by, e.m.Key, store.Webhook{Name: "x", Format: JSON, Host: "h", Kinds: []string{KindApp}}, "https://h.example.test/a")
	if err != nil || open != 0 {
		t.Fatalf("open = %d, %v", open, err)
	}
	e.now = time.Now()
	e.want(0)
	w.Kinds = []string{KindApp, KindDeploy} // switched on later
	if _, open, err = e.st.SaveWebhook(e.by, e.m.Key, w, ""); err != nil || open != 1 {
		t.Fatalf("open = %d, %v", open, err)
	}
	e.now = time.Now()
	e.want(0)
	e.deploy("live", "")
	e.now = time.Now()
	e.want(0) // it never heard of the problem
	e.deploy("failed", "new")
	e.now = time.Now()
	e.want(0, "new")
}

func TestWhoIsTold(t *testing.T) {
	t.Parallel()
	e := setup(t)
	other, err := e.st.CreateTeam("b")
	must(t, err)
	e.hook(e.owner(other), "/other", Kinds...)
	e.hook(e.by, "/crons", KindCron)
	w := e.hook(e.by, "/mine", KindDeploy)
	pv, err := e.st.EnsurePreview(store.Preview{ProjectID: e.p.ID, Branch: "feat", Label: "shop-git-feat"})
	must(t, err)
	fail := func(preview string) {
		t.Helper()
		d, err := e.st.CreateServiceDeploy(e.svc, store.Deploy{Ref: "main", PreviewID: preview})
		must(t, err)
		d.Status, d.Error = "failed", "no "+preview
		must(t, e.st.UpdateDeploy(d))
		e.now = time.Now()
	}
	fail(pv.ID)
	e.want(0)
	fail("")
	e.want(0, "/mine Deploy failed: shop / web at")
	w.Previews = true
	_, _, err = e.st.SaveWebhook(e.by, e.m.Key, w, "")
	must(t, err)
	fail(pv.ID)
	e.want(0, "/mine Deploy failed: shop / web (preview of feat)")
}

func TestWebhookThatIsDown(t *testing.T) {
	t.Parallel()
	e := setup(t)
	d := e.deploy("live", "")
	w := e.hook(e.by, "/a", Kinds...)
	e.code = 500
	e.crash(d, 1)
	e.want(0)
	state := func() store.Webhook {
		t.Helper()
		x, err := e.st.Webhook(store.DefaultTeam, w.ID)
		must(t, err)
		return x
	}
	if x := state(); x.Error != "it answered 500 Internal Server Error" || x.FailedAt == nil {
		t.Fatalf("not shown: %+v", x)
	}
	e.code = 204
	e.want(time.Second) // not before the next try
	e.want(time.Minute, "App crashed")
	if x := state(); x.Error != "" || x.SentAt == nil {
		t.Fatalf("still shown: %+v", x)
	}
	// It is down for the whole of a problem: that is told once, with its end.
	e.want(calm, "Fine again")
	e.code = 500
	e.crash(d, 1)
	e.want(0)
	e.now = e.now.Add(time.Hour)
	e.look(0)
	e.look(time.Hour)
	e.code = 204
	e.want(2*time.Hour, "App crashed: shop / web", "It is fine again.")
	e.want(time.Hour)
}

func TestLimitAndMerge(t *testing.T) {
	t.Parallel()
	e := setup(t)
	e.hook(e.by, "/a", Kinds...)
	n, told := 0, 0
	start := time.Now()
	for i := range 60 {
		e.deploy("failed", fmt.Sprintf("reason %d", i))
		e.now = time.Now()
		n += len(e.look(0))
	}
	if n != perHour/2 {
		t.Errorf("%d messages at once, want %d", n, perHour/2)
	}
	for m := range 60 {
		e.now = start.Add(time.Duration(m) * time.Minute)
		n += len(e.look(0))
	}
	if n > perHour {
		t.Errorf("%d messages in an hour", n)
	}
	// Many problems at once are few messages, and none is left out.
	e.now = start.Add(5 * time.Hour)
	for i := range 25 {
		s, err := e.st.CreateService(store.Service{ProjectID: e.p.ID, Name: fmt.Sprintf("s%d", i), Type: store.TypeWorker})
		must(t, err)
		e.svc = s
		e.rec.trouble[e.deploy("live", "").ID] = strings.Repeat("long ", 100)
	}
	for range 10 {
		for _, s := range e.look(time.Minute) {
			if len(s) > maxMessage+10 {
				t.Errorf("a message of %d bytes", len(s))
			}
			told += strings.Count(s, "App does not answer")
		}
	}
	if told != 25 {
		t.Errorf("%d problems told, want 25", told)
	}
}

func TestSlowWebhookHoldsUpNobody(t *testing.T) {
	t.Parallel()
	e := setup(t)
	block := make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(block) })
	slow := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-block }))
	defer slow.Close()
	defer once.Do(func() { close(block) })
	c := e.toServer()
	fast := c.Transport.(*http.Transport).DialContext
	c.Transport.(*http.Transport).DialContext = func(ctx context.Context, n, a string) (net.Conn, error) {
		if strings.HasPrefix(a, "slow.") {
			return (&net.Dialer{}).DialContext(ctx, n, slow.Listener.Addr().String())
		}
		return fast(ctx, n, a)
	}
	e.m.HTTP = c
	_, _, err := e.st.SaveWebhook(e.by, e.m.Key, store.Webhook{Name: "slow", Format: JSON, Host: "slow.example.test", Kinds: Kinds}, "https://slow.example.test/x")
	must(t, err)
	e.hook(e.by, "/fast", Kinds...)
	e.deploy("failed", "no")
	begin := time.Now()
	must(t, e.m.look(context.Background(), time.Now()))
	must(t, e.m.look(context.Background(), time.Now()))
	if d := time.Since(begin); d > 2*time.Second {
		t.Errorf("two looks took %v", d)
	}
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		e.mu.Lock()
		n := len(e.got)
		e.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("the other webhook got %d messages", n)
		}
	}
	once.Do(func() { close(block) })
	e.m.wg.Wait()
}

const token = "aVerySecretToken1234567890"

// The limits of sending, against servers that try to get around them.
func TestPostIsLimited(t *testing.T) {
	e := setup(t)
	var logged bytes.Buffer
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	defer slog.SetDefault(was)
	hits := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/redirect/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/landed", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("/landed", func(http.ResponseWriter, *http.Request) { hits++ })
	mux.HandleFunc("/huge/", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(400)
		for range 1 << 10 {
			if _, err := w.Write(bytes.Repeat([]byte("x"), 1<<20)); err != nil {
				return
			}
		}
		t.Error("read a gigabyte")
	})
	mux.HandleFunc("/hang/", func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // only then does the server see that the client left
		<-r.Context().Done()
	})
	mux.HandleFunc("/echo/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
		_, _ = io.WriteString(w, "no webhook\n\x1b[31m\u202e "+r.URL.String()+" "+token+" "+strings.ToLower(token)) //nolint:gosec // G705: a test server that echoes on purpose
	})
	e.srv.Config.Handler = mux
	send := func(ctx context.Context, m *Manager, host, path string) string {
		t.Helper()
		by := e.by
		w, _, err := e.st.SaveWebhook(by, m.Key, store.Webhook{Name: "x", Format: JSON, Host: host, Kinds: Kinds}, "https://"+host+path+token)
		must(t, err)
		err = m.Test(ctx, w)
		if x, serr := e.st.Webhook(store.DefaultTeam, w.ID); serr != nil || x.Error == "" || strings.Contains(x.Error+logged.String(), "no webhook") || strings.Contains(x.Error, "xxx") {
			t.Errorf("%s: stored or logged what the other side said: %q %v", path, x.Error, serr)
		}
		must(t, e.st.DeleteWebhook(by, w.ID))
		if err == nil {
			t.Fatalf("%s: it went out", path)
		}
		if strings.Contains(strings.ToLower(err.Error()+logged.String()), strings.ToLower(token)) {
			t.Errorf("%s: the URL shows: %v\n%s", path, err, logged.String())
		}
		return err.Error()
	}
	// The real client, but for where it connects.
	c := Client()
	tr := c.Transport.(*http.Transport)
	tr.DialContext, tr.TLSClientConfig = e.toServer().Transport.(*http.Transport).DialContext, e.srv.Client().Transport.(*http.Transport).TLSClientConfig
	e.m.HTTP = c
	ctx := context.Background()
	if got := send(ctx, e.m, "h.example.test", "/redirect/"); !strings.Contains(got, "redirects") || hits != 0 {
		t.Errorf("redirect: %q, %d hits", got, hits)
	}
	if got := send(ctx, e.m, "h.example.test", "/echo/"); got != "it answered 404 Not Found: no webhook [31m [redacted] [redacted] [redacted]" {
		t.Errorf("echo: %q", got)
	}
	if got := send(ctx, e.m, "h.example.test", "/huge/"); len(got) > 400 || !strings.HasPrefix(got, "it answered 400 Bad Request: xxx") {
		t.Errorf("huge: %q", got)
	}
	defer func(was time.Duration) { sendTimeout = was }(sendTimeout)
	sendTimeout = time.Second
	begin := time.Now()
	if got := send(ctx, e.m, "h.example.test", "/hang/"); got != "it did not answer within 1 seconds" || time.Since(begin) > sendTimeout+3*time.Second {
		t.Errorf("hang: %q after %v", got, time.Since(begin))
	}
	// localhost has an address, but none that is public: found at the connection.
	real := &Manager{Store: e.st, Key: e.m.Key, Records: e.rec}
	_, port, _ := net.SplitHostPort(e.srv.Listener.Addr().String())
	if got := send(ctx, real, "localhost:"+port, "/echo/"); !strings.Contains(got, "not a public address") || strings.Contains(got, "127.0.0.1") {
		t.Errorf("private: %q", got)
	}
}

func TestCheckURL(t *testing.T) {
	for raw, ok := range map[string]bool{
		"https://discord.com/api/webhooks/1/abc": true, "https://chat.example.test:8443/hooks/x?thread=1": true, "https://203.0.113.5/x": true,
		"http://discord.com/api": false, "https://u:p@example.test/x": false, "https://127.0.0.1/x": false, "https://10.1.2.3/x": false, "https://[::1]/x": false, "https://169.254.169.254/latest": false,
		"https://": false, "https://a b/x": false, "https://example.test/#x": false, "ftp://example.test": false, "https://example.test/\nx": false, "": false, "https://example.test/" + strings.Repeat("x", 3000): false,
	} {
		if _, err := CheckURL(raw); (err == nil) != ok {
			t.Errorf("%q: %v", raw, err)
		}
	}
	for host, want := range map[string]string{"discord.com": Discord, "ptb.discord.com": Discord, "evildiscord.com": JSON, "hooks.slack.com": Slack, "x.test": JSON} {
		if got := FormatFor(host); got != want {
			t.Errorf("%s: %s", host, got)
		}
	}
}

// Text of an app or a commit can neither mention anyone, nor link, nor format.
func TestUntrustedText(t *testing.T) {
	m := &Manager{DashboardURL: "https://api.example.test"}
	evil := "@everyone <@123> <!channel> <!here|x> [click](https://evil.test) **b** `c` https://evil.test <https://evil.test|ok> &lt;\n# big\u202e\x00"
	it := item{state: stateNew, Alert: store.Alert{Kind: KindDeploy, Title: "Deploy failed", Subject: "shop / web (preview of @here)", Reason: clean(evil, maxReason), Path: "/projects/shop"}}
	text := func(format string) string {
		t.Helper()
		b, n := m.message(format, []item{it})
		var v struct {
			Content, Text string
			Mentions      *struct{ Parse []string } `json:"allowed_mentions"`
			Mrkdwn, Link  *bool
			LinkNames     *bool `json:"link_names"`
		}
		if err := json.Unmarshal(b, &v); err != nil || n != 1 {
			t.Fatalf("%s: %v", b, err)
		}
		if format == Discord && (v.Mentions == nil || v.Mentions.Parse == nil || len(v.Mentions.Parse) != 0) {
			t.Errorf("mentions are allowed: %s", b)
		}
		if format == Slack && (v.Mrkdwn == nil || *v.Mrkdwn || v.LinkNames == nil || *v.LinkNames) {
			t.Errorf("markup is on: %s", b)
		}
		return v.Content + v.Text
	}
	if got := text(JSON); strings.Contains(got, "@everyone") || strings.Contains(got, "@here") {
		t.Errorf("json: %s", got)
	}
	for _, f := range []string{Discord, Slack} {
		got := text(f)
		for _, bad := range []string{"@everyone", "@here", "@123", "https://evil", "\n", "\u202e", "\x00"} {
			if strings.Contains(got, bad) {
				t.Errorf("%s has %q: %s", f, bad, got)
			}
		}
		if !strings.HasSuffix(got, " <https://api.example.test/projects/shop>") {
			t.Errorf("%s has no link: %s", f, got)
		}
	}
	if got := text(Discord); !strings.Contains(got, `\*\*b\*\*`) || !strings.Contains(got, `\[click\]\(`) || !strings.Contains(got, `\<\!`) && !strings.Contains(got, `\<!`) {
		t.Errorf("discord: %s", got)
	}
	if got := text(Slack); strings.Count(got, "<") != 1 || !strings.Contains(got, "&amp;lt;") {
		t.Errorf("slack: %s", got)
	}
}

// An app that cannot be woken is a problem, not one that sleeps, until it is up.
func TestAppThatDoesNotWake(t *testing.T) {
	t.Parallel()
	e := setup(t)
	d := e.deploy("live", "")
	e.hook(e.by, "/a", Kinds...)
	e.rec.resting[d.ID], e.rec.trouble[d.ID] = proxy.NapFailed, "the app exited with code 3"
	e.want(0, "App does not wake: shop / web", "the app exited with code 3.")
	e.rec.resting[d.ID] = proxy.NapWaking // somebody visits again
	e.want(time.Minute)
	e.rec.resting[d.ID] = proxy.NapFailed
	e.want(time.Minute)
	e.rec.resting[d.ID] = proxy.NapAsleep // hanrel started again, and knows only this
	delete(e.rec.trouble, d.ID)
	e.want(time.Minute)
	e.rec.resting[d.ID] = ""
	e.want(time.Minute, "Fine again: shop / web")
}

// Webhooks that are down take nothing from the one that works.
func TestDeadWebhooksTakeNoBudget(t *testing.T) {
	t.Parallel()
	e := setup(t)
	e.m.HTTP = &http.Client{Transport: deadPaths{e.m.HTTP.Transport}}
	for i := range 9 {
		e.hook(e.by, fmt.Sprintf("/dead%d", i), Kinds...)
	}
	e.hook(e.by, "/live", Kinds...)
	d := e.deploy("live", "")
	start := e.now
	e.rec.low = true
	e.want(0, "/live Server is low")
	for e.now.Before(start.Add(3 * time.Hour)) {
		e.look(5 * time.Minute)
	}
	e.rec.trouble[d.ID] = "down"
	e.want(time.Second, "/live App does not answer")
}

type deadPaths struct{ http.RoundTripper }

func (d deadPaths) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasPrefix(r.URL.Path, "/dead") {
		return nil, io.ErrUnexpectedEOF
	}
	return d.RoundTripper.RoundTrip(r)
}

// Previews come back after production, and have their own time for it.
func TestPreviewsSettleLater(t *testing.T) {
	t.Parallel()
	e := setup(t)
	pv, err := e.st.EnsurePreview(store.Preview{ProjectID: e.p.ID, Branch: "feat", Label: "shop-git-feat"})
	must(t, err)
	d, err := e.st.CreateServiceDeploy(e.svc, store.Deploy{Ref: "feat", PreviewID: pv.ID})
	must(t, err)
	d.Status = "live"
	must(t, e.st.UpdateDeploy(d))
	_, _, err = e.st.SaveWebhook(e.by, e.m.Key, store.Webhook{Name: "x", Format: JSON, Host: "h", Kinds: Kinds, Previews: true}, "https://h.example.test/a")
	must(t, err)
	e.m.Every, e.m.Settle = 5*time.Millisecond, 200*time.Millisecond
	e.rec.trouble[d.ID] = "not back yet"
	production, previews := make(chan struct{}), make(chan struct{})
	close(production)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); e.m.Run(ctx, production, previews) }()
	count := func() int {
		e.mu.Lock()
		defer e.mu.Unlock()
		return len(e.got)
	}
	time.Sleep(400 * time.Millisecond) // production has settled
	if n := count(); n != 0 {
		t.Errorf("%d messages before previews are back", n)
	}
	close(previews)
	for end := time.Now().Add(5 * time.Second); count() == 0 && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond)
	}
	if n := count(); n != 1 {
		t.Errorf("%d messages once they had their time", n)
	}
	cancel()
	<-done
}
