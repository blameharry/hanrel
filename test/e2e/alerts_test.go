//go:build integration

package e2e

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/alerts"
	"github.com/blameharry/hanrel/internal/serve"
	"github.com/blameharry/hanrel/internal/store"
)

// An app that really crashes, again and again, is one message, and one more once
// it stays up; a restart of hanrel in between says nothing. The same for its
// database. The webhook is a server of the test's own.
func TestAlerts(t *testing.T) {
	var mu sync.Mutex
	var got []string
	hook := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var in struct{ Content string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		mu.Lock()
		got = append(got, in.Content)
		mu.Unlock()
	}))
	defer hook.Close()
	client := hook.Client()
	tr := client.Transport.(*http.Transport)
	tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", hook.Listener.Addr().String())
	}
	tr.TLSClientConfig.InsecureSkipVerify = true //nolint:gosec // G402: the test's own server
	const calm = 15 * time.Second
	opts := func(o *serve.Options) {
		o.Alerts = func(m *alerts.Manager) { m.HTTP, m.Every, m.Settle, m.Calm = client, time.Second, 5*time.Second, calm }
	}
	// messages waits for n in all, and then for as long as a repeat would take.
	messages := func(n int, last ...string) {
		t.Helper()
		for end := time.Now().Add(calm + 30*time.Second); ; time.Sleep(200 * time.Millisecond) {
			mu.Lock()
			now := len(got)
			mu.Unlock()
			if now >= n {
				break
			}
			if time.Now().After(end) {
				t.Fatalf("%d messages, want %d: %q", now, n, got)
			}
		}
		time.Sleep(3 * time.Second)
		mu.Lock()
		defer mu.Unlock()
		if len(got) != n {
			t.Fatalf("%d messages, want %d: %q", len(got), n, got)
		}
		for _, s := range last {
			if !strings.Contains(got[n-1], s) {
				t.Errorf("message %q does not have %q", got[n-1], s)
			}
		}
	}

	dir := t.TempDir()
	h, stopServe := startServeOpts(t, dir, opts)
	t.Cleanup(func() { _ = stopServe() })
	var p store.Project
	h.call(t, "POST", "/api/projects", map[string]any{"name": project, "repoUrl": repo(t, "app"), "port": 3000}, &p)
	t.Cleanup(func() { cleanup(t, dir, p.ID) })
	t.Cleanup(func() { removeDatabases(t, dir) })
	t.Cleanup(func() { _ = stopServe() })
	h.setEnv(t, "ECHO_SECRET", secret)
	h.call(t, "PATCH", "/api/projects/"+project+"/services/web", map[string]any{"command": []string{"node", "-e",
		"require('http').createServer((q, r) => { if (q.url === '/crash') { console.error('dying ' + process.env.ECHO_SECRET); process.exit(7) } r.end('up') }).listen(3000)"}}, nil)
	h.call(t, "POST", "/api/alerts/webhooks", map[string]any{"url": "https://discord.com/api/webhooks/1/" + secret}, nil)
	dep := h.deploy(t, "/api/projects/"+project+"/deploys", map[string]any{})
	time.Sleep(6 * time.Second) // hanrel has been up for long enough
	messages(0)

	up := func() {
		t.Helper()
		for end := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
			if code, body, err := h.get(); err == nil && code == 200 && body == "up" {
				return
			}
			if time.Now().After(end) {
				t.Fatal("the app does not come back")
			}
		}
	}
	for range 3 {
		up()
		req, _ := http.NewRequest("GET", h.proxy+"/crash", nil)
		req.Host = host
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}
	up()
	messages(1, "**App crashed: "+project+" / web**", "the app exited with code 7.", "/projects/"+project+"/deploys/"+dep.ID+">")

	if err := stopServe(); err != nil {
		t.Fatal(err)
	}
	token := h.token
	h, stopServe = startServeOpts(t, dir, opts)
	h.token = token
	messages(2, "**Fine again: "+project+" / web**")

	h.call(t, "POST", "/api/projects/"+project+"/databases", map[string]any{"name": "cache", "engine": "redis"}, nil)
	var db store.Database
	for end := time.Now().Add(3 * time.Minute); db.Status != store.DBAvailable; time.Sleep(200 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("database: %+v", db)
		}
		h.call(t, "GET", "/api/projects/"+project+"/databases/cache", nil, &db)
	}
	dockerOut(t, "exec", "hanrel-"+db.ID, "sh", "-c", "kill -TERM 1") // from the inside: nobody asked Docker for it
	messages(3, "**Database crashed: "+project+" / cache**", "the database exited with code ")
	messages(4, "**Fine again: "+project+" / cache**")
	mu.Lock()
	defer mu.Unlock()
	if s := strings.Join(got, "\n"); strings.Contains(s, secret) || strings.Contains(s, "dying") {
		t.Errorf("a secret or a log line was sent: %s", s)
	}
}
