package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeAPI answers the manifest and app routes and records posted codes.
func fakeAPI(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var codes []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/github/manifest":
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "hanrel-x", "redirect_url": r.URL.Query().Get("redirect")})
		case r.Method == "POST" && r.URL.Path == "/api/github/app":
			var in struct{ Code string }
			_ = json.NewDecoder(r.Body).Decode(&in)
			mu.Lock()
			codes = append(codes, in.Code)
			mu.Unlock()
			w.WriteHeader(201)
			_, _ = io.WriteString(w, `{"appId":1,"slug":"hanrel-x","installUrl":"https://github.com/apps/hanrel-x/installations/new"}`)
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), codes...)
	}
}

func TestGitHubSetupState(t *testing.T) {
	api, posted := fakeAPI(t)
	var out bytes.Buffer
	c := &client{base: api.URL, token: "tok", out: &out, errOut: io.Discard, hc: api.Client()}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	local := "http://" + ln.Addr().String()
	done := make(chan error, 1)
	go func() { done <- c.githubSetup(ln, "acme", time.Minute) }()

	resp, err := http.Get(local + "/")
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	m := regexp.MustCompile(`action="https://github.com/organizations/acme/settings/apps/new\?state=([0-9a-f]{64})"`).FindSubmatch(page)
	if m == nil || !strings.Contains(string(page), `name="manifest"`) || !strings.Contains(string(page), "hanrel-x") {
		t.Fatalf("page:\n%s", page)
	}
	state := string(m[1])

	get := func(host, query string) int {
		req, _ := http.NewRequest("GET", local+"/callback?"+query, nil)
		if host != "" {
			req.Host = host
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	wrong := strings.Repeat("0", 64)
	if code := get("", "code=c1&state="+wrong); code != 400 {
		t.Fatalf("wrong state: %d", code)
	}
	if code := get("", "code=c1"); code != 400 {
		t.Fatalf("no state: %d", code)
	}
	// A DNS rebinding page reaches the loopback port under another host name.
	if code := get("evil.example", "code=c1&state="+state); code != 400 {
		t.Fatalf("foreign host: %d", code)
	}
	if p := posted(); len(p) != 0 {
		t.Fatalf("posted %v before the right state", p)
	}
	if code := get("", "code=code-secret-xyz&state="+state); code != 200 {
		t.Fatalf("right state: %d", code)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("setup did not return")
	}
	if p := posted(); len(p) != 1 || p[0] != "code-secret-xyz" {
		t.Fatalf("posted %v", p)
	}
	if s := out.String(); !strings.Contains(s, "https://github.com/apps/hanrel-x/installations/new") || strings.Contains(s, "code-secret") {
		t.Fatalf("output:\n%s", s)
	}
}

func TestGitHubSetupBadOrg(t *testing.T) {
	t.Setenv("HANREL_TOKEN", "x")
	t.Setenv("HANREL_URL", "http://127.0.0.1:1")
	for _, org := range []string{"a/b", "-x/../", strings.Repeat("o", 40), "a b"} {
		if err := run([]string{"github", "setup", "--org", org}, nil, io.Discard, io.Discard); err == nil {
			t.Errorf("org %q accepted", org)
		}
	}
}

func TestGitHubAssign(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, r.Method+" "+r.URL.Path+" "+string(b))
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(srv.Close)
	c := &client{base: srv.URL, token: "tok", out: io.Discard, errOut: io.Discard, hc: srv.Client()}
	if err := c.command([]string{"github", "assign", "7", "tm_b"}); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]string{{"github", "assign", "x", "tm_b"}, {"github", "assign", "0", "tm_b"}, {"github", "assign", "7"}} {
		if err := c.command(bad); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
	if len(got) != 1 || got[0] != `PUT /api/github/installations/7/team {"team":"tm_b"}` {
		t.Fatalf("requests %q", got)
	}
}
