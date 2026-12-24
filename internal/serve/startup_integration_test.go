//go:build integration

package serve

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/store"
)

// The first start after an update shows everything while a slow app comes back,
// but changes nothing before it is ready. A plain restart takes changes at once,
// whatever that app does.
func TestStartupAfterUpdateAndRestart(t *testing.T) {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	id := hex.EncodeToString(b)
	name, img := "slow"+id, "hanrel-test-startup:"+id
	docker(t, "FROM "+slowBase+"\nCMD [\"sh\",\"-c\",\"sleep 6; exec nginx -g 'daemon off;'\"]\n", "build", "-q", "-t", img, "-")
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "hanrel.db"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := st.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: name, RepoURL: "https://example.com/slow.git", Port: 8080})
	if err != nil {
		t.Fatal(err)
	}
	dep, err := st.CreateDeploy(store.Deploy{ProjectID: p.ID, Ref: "main", Image: img, Status: "live"})
	if err != nil {
		t.Fatal(err)
	}
	key, err := loadKey(st, filepath.Join(dir, "master.key"))
	if err == nil {
		err = auditServer(st, key, Options{Version: "v1"}.running()) // what ran before
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	container := "hanrel-" + name + "-" + dep.ID
	t.Cleanup(func() {
		for _, args := range [][]string{{"rm", "-f", container}, {"network", "rm", "hanrel-" + name}, {"rmi", img}} {
			_ = exec.Command("docker", args...).Run() //nolint:gosec // G204: fixed binary, args built from a random hex id
		}
	})
	sockDir, err := os.MkdirTemp("/tmp", "hn") // a unix socket path has about 100 bytes
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(sockDir) }()
	sock := filepath.Join(sockDir, "s")
	systemd, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: sock, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = systemd.Close() }()
	t.Setenv("NOTIFY_SOCKET", sock)

	for _, update := range []bool{true, false} {
		if !update { // it has to start again
			docker(t, "", "kill", container)
		}
		listen := func() net.Listener {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			return ln
		}
		httpLn, apiLn := listen(), listen()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- Run(ctx, Options{DataDir: dir, BaseDomain: "localtest", Version: "v2", AllowRootful: true, HTTPListener: httpLn, APIListener: apiLn})
		}()
		hc := &http.Client{Timeout: 15 * time.Second}
		ask := func(method string, ln net.Listener, path, host string) (int, string) {
			t.Helper()
			req, _ := http.NewRequest(method, "http://"+ln.Addr().String()+path, strings.NewReader(`{"email":"a@example.test","password":"wrong"}`))
			if host != "" {
				req.Host = host
			}
			if method == "POST" { // as the dashboard sends it
				req.Header.Set("Origin", "http://"+ln.Addr().String())
				req.Header.Set("Sec-Fetch-Site", "same-origin")
			}
			resp, err := hc.Do(req)
			if err != nil {
				t.Fatalf("update %v: %s %s: %v", update, method, path, err)
			}
			defer func() { _ = resp.Body.Close() }()
			body, _ := io.ReadAll(resp.Body)
			return resp.StatusCode, string(body)
		}
		host := name + ".localtest"
		if code, body := ask("GET", apiLn, "/api/auth/state", ""); code != 200 {
			t.Errorf("update %v: the API: %d %s", update, code, body)
		}
		if code, _ := ask("GET", httpLn, "/", host); code != 503 {
			t.Errorf("update %v: the slow app answers %d while the API is up, want 503", update, code)
		}
		code, body := ask("POST", apiLn, "/api/auth/login", "")
		if refused := code == 503 && strings.Contains(body, `"updating"`); refused != update {
			t.Errorf("update %v: signing in before it is ready: %d %s", update, code, body)
		}
		_ = systemd.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		if _, err := systemd.Read(make([]byte, 64)); err == nil {
			t.Errorf("update %v: ready before the app had its time", update)
		}
		_ = systemd.SetReadDeadline(time.Now().Add(90 * time.Second))
		if _, err := systemd.Read(make([]byte, 64)); err != nil {
			t.Fatalf("update %v: never ready: %v", update, err)
		}
		if code, _ := ask("GET", httpLn, "/", host); code != 200 {
			t.Errorf("update %v: ready, but the app answers %d", update, code)
		}
		for end := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if code, body = ask("POST", apiLn, "/api/auth/login", ""); code != 503 {
				break
			} else if time.Now().After(end) {
				t.Fatalf("update %v: changes are refused once it is ready: %s", update, body)
			}
		}
		cancel()
		if err := <-done; err != nil {
			t.Errorf("update %v: Run: %v", update, err)
		}
	}
}
