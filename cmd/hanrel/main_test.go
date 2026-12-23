package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestCheckAPIAddr(t *testing.T) {
	for addr, needsTLS := range map[string]bool{
		"127.0.0.1:7070": false,
		"[::1]:7070":     false,
		"localhost:7070": false,
		":7070":          true,
		"0.0.0.0:7070":   true,
		"10.0.0.5:7070":  true,
		"example.com:1":  true,
	} {
		if err := checkAPIAddr(addr, false); (err != nil) != needsTLS {
			t.Errorf("%s without tls: %v", addr, err)
		}
		if err := checkAPIAddr(addr, true); err != nil {
			t.Errorf("%s with tls: %v", addr, err)
		}
	}
	if checkAPIAddr("nonsense", false) == nil {
		t.Error("bad addr accepted")
	}
}

func TestCheckDataDir(t *testing.T) {
	for _, d := range []string{"", "relative/dir", "./x"} {
		if checkDataDir(d) == nil {
			t.Errorf("%q accepted", d)
		}
	}
	if err := checkDataDir("/var/lib/hanrel"); err != nil {
		t.Error(err)
	}
}

func TestCheckClientURL(t *testing.T) {
	for u, ok := range map[string]bool{
		"http://127.0.0.1:7070":   true,
		"http://localhost:7070":   true,
		"https://api.example.com": true,
		"http://api.example.com":  false,
		"ftp://127.0.0.1":         false,
	} {
		if err := checkClientURL(u); (err == nil) != ok {
			t.Errorf("%s: %v", u, err)
		}
	}
}

func TestInterleavedArgs(t *testing.T) {
	fs := newFlagSet("deploy")
	ref := fs.String("ref", "", "")
	wait := fs.Bool("wait", false, "")
	pos, err := parseArgs(fs, []string{"app", "--ref", "v1", "--wait"})
	if err != nil || !slices.Equal(pos, []string{"app"}) || *ref != "v1" || !*wait {
		t.Fatalf("pos %v ref %q wait %v err %v", pos, *ref, *wait, err)
	}
}

// env set reads the value from stdin so it never appears in argv.
func TestEnvSetFromStdin(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Value string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		got = append(got, r.Method+" "+r.URL.Path+" "+in.Value)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	t.Setenv("HANREL_URL", srv.URL)
	t.Setenv("HANREL_TOKEN", "tok")
	for _, c := range []struct {
		args       []string
		stdin      string
		want, warn string
	}{
		{[]string{"env", "set", "app", "API_KEY"}, "s3cret\n", "PUT /api/projects/app/env/API_KEY s3cret", ""},
		{[]string{"env", "set", "app", "API_KEY=-"}, "multi\nline\r\n", "PUT /api/projects/app/env/API_KEY multi\nline", ""},
		{[]string{"env", "set", "app", "API_KEY=inline"}, "", "PUT /api/projects/app/env/API_KEY inline", "exposes"},
	} {
		got = nil
		var out, errOut bytes.Buffer
		if err := run(c.args, strings.NewReader(c.stdin), &out, &errOut); err != nil {
			t.Fatalf("%v: %v", c.args, err)
		}
		if len(got) != 1 || got[0] != c.want {
			t.Errorf("%v: sent %q, want %q", c.args, got, c.want)
		}
		if (c.warn == "") != (errOut.Len() == 0) || !strings.Contains(errOut.String(), c.warn) {
			t.Errorf("%v: stderr %q", c.args, errOut.String())
		}
	}
}

// An empty value (say, stdin closed by mistake) is refused unless asked for.
func TestEnvSetRefusesEmpty(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Value string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		got = append(got, in.Value)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	t.Setenv("HANREL_URL", srv.URL)
	t.Setenv("HANREL_TOKEN", "tok")
	for _, args := range [][]string{{"env", "set", "app", "K"}, {"env", "set", "app", "K=-"}, {"env", "set", "app", "K="}} {
		for _, stdin := range []string{"", "\n"} {
			if err := run(args, strings.NewReader(stdin), io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "--allow-empty") {
				t.Errorf("%v stdin %q: err %v, want a refusal naming --allow-empty", args, stdin, err)
			}
		}
	}
	if len(got) != 0 {
		t.Fatalf("sent %q", got)
	}
	if err := run([]string{"env", "set", "app", "K", "--allow-empty"}, strings.NewReader(""), io.Discard, io.Discard); err != nil || len(got) != 1 || got[0] != "" {
		t.Fatalf("--allow-empty: %v, sent %q", err, got)
	}
}

// Turning private egress on warns on stderr; turning it off does not.
func TestProjectSetPrivateEgressWarns(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, r.Method+" "+r.URL.Path+" "+string(b))
		_, _ = io.WriteString(w, `{"name":"app"}`)
	}))
	defer srv.Close()
	t.Setenv("HANREL_URL", srv.URL)
	t.Setenv("HANREL_TOKEN", "tok")
	const warning = "warning: app's containers can now reach private network ranges (your VPC and other hosts). Cloud metadata and this host stay blocked, and builds stay blocked."
	for _, c := range []struct {
		flag, body string
		warn       bool
	}{
		{"--private-egress=true", `{"privateEgress":true}`, true},
		{"--private-egress=false", `{"privateEgress":false}`, false},
	} {
		got = nil
		var out, errOut bytes.Buffer
		if err := run([]string{"project", "set", "app", c.flag}, strings.NewReader(""), &out, &errOut); err != nil {
			t.Fatalf("%s: %v", c.flag, err)
		}
		if len(got) != 1 || strings.TrimSpace(got[0]) != "PATCH /api/projects/app "+c.body {
			t.Errorf("%s: sent %q", c.flag, got)
		}
		if strings.Contains(errOut.String(), warning) != c.warn {
			t.Errorf("%s: stderr %q", c.flag, errOut.String())
		}
	}
	// A flag is required, and must be a bool.
	for _, args := range [][]string{{"project", "set", "app"}, {"project", "set", "app", "--fork-preview-env=maybe"}} {
		if err := run(args, strings.NewReader(""), io.Discard, io.Discard); err == nil {
			t.Fatalf("%v accepted", args)
		}
	}

	// Fork preview env warns that fork code sees preview env vars.
	for _, c := range []struct {
		flag, body string
		warn       bool
	}{
		{"--fork-preview-env=true", `{"forkPreviewEnv":true}`, true},
		{"--fork-preview-env=false", `{"forkPreviewEnv":false}`, false},
	} {
		got = nil
		var errOut bytes.Buffer
		if err := run([]string{"project", "set", "app", c.flag}, strings.NewReader(""), io.Discard, &errOut); err != nil {
			t.Fatalf("%s: %v", c.flag, err)
		}
		if len(got) != 1 || strings.TrimSpace(got[0]) != "PATCH /api/projects/app "+c.body {
			t.Errorf("%s: sent %q", c.flag, got)
		}
		if strings.Contains(errOut.String(), "fork pull requests to app") != c.warn || strings.Contains(errOut.String(), "private network") {
			t.Errorf("%s: stderr %q", c.flag, errOut.String())
		}
	}
}

func TestEnvSetPreview(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.RequestURI()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	t.Setenv("HANREL_URL", srv.URL)
	t.Setenv("HANREL_TOKEN", "tok")
	if err := run([]string{"env", "set", "app", "K", "--preview"}, strings.NewReader("v\n"), io.Discard, io.Discard); err != nil || got != "/api/projects/app/env/K?environment=preview" {
		t.Fatalf("--preview: %v, sent %q", err, got)
	}
	if err := run([]string{"env", "set", "app", "K"}, strings.NewReader("v\n"), io.Discard, io.Discard); err != nil || got != "/api/projects/app/env/K" {
		t.Fatalf("default: %v, sent %q", err, got)
	}
}

func TestPreviewsApprove(t *testing.T) {
	sha := strings.Repeat("a", 40)
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		calls = append(calls, r.Method+" "+r.URL.RequestURI()+" "+string(b))
		if r.Method == "GET" {
			_, _ = io.WriteString(w, `{"pr":6,"sha":"`+sha+`","headRepo":"eve/web","branch":"feat","user":"eve","title":"Fix\u001b[2J it","state":"open"}`)
			return
		}
		_, _ = io.WriteString(w, `{"pr":6,"sha":"`+sha+`"}`)
	}))
	defer srv.Close()
	t.Setenv("HANREL_URL", srv.URL)
	t.Setenv("HANREL_TOKEN", "tok")
	approve := "POST /api/projects/web/previews/6/approve {\"sha\":\"" + sha + "\"}"

	// --sha sends exactly that commit, without asking.
	if err := run([]string{"previews", "approve", "web", "6", "--sha", sha}, strings.NewReader(""), io.Discard, io.Discard); err != nil || len(calls) != 1 || calls[0] != approve {
		t.Fatalf("%v: sent %q", err, calls)
	}
	// Without --sha and without a terminal it refuses and sends nothing.
	calls = nil
	if err := run([]string{"previews", "approve", "web", "6"}, strings.NewReader("y\n"), io.Discard, io.Discard); !errors.Is(err, errUsage) || len(calls) != 0 {
		t.Fatalf("no tty: %v, sent %q", err, calls)
	}

	defer func(f func(io.Reader) bool) { isTerminal = f }(isTerminal)
	isTerminal = func(io.Reader) bool { return true }
	// On a terminal it shows the head and approves only on yes.
	var shown bytes.Buffer
	if err := run([]string{"previews", "approve", "web", "6"}, strings.NewReader("n\n"), io.Discard, &shown); err == nil || len(calls) != 1 || !strings.HasPrefix(calls[0], "GET /api/projects/web/previews/6") {
		t.Fatalf("declined: %v, sent %q", err, calls)
	}
	for _, want := range []string{"eve/web", "feat", "approve " + sha + "? [y/N]", `"Fix[2J it"`} {
		if !strings.Contains(shown.String(), want) {
			t.Fatalf("prompt lacks %q:\n%s", want, shown.String())
		}
	}
	if strings.Contains(shown.String(), "\x1b") {
		t.Fatal("terminal escape from the PR title reached the terminal")
	}
	calls = nil
	if err := run([]string{"previews", "approve", "web", "6"}, strings.NewReader("y\n"), io.Discard, io.Discard); err != nil || len(calls) != 2 || calls[1] != approve {
		t.Fatalf("confirmed: %v, sent %q", err, calls)
	}
}

// dns set reads the token from stdin and never prints it.
func TestDNSSetFromStdin(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Provider, Token string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		got = append(got, r.Method+" "+r.URL.Path+" "+in.Provider+" "+in.Token)
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"message":"restart hanrel serve to apply"}`)
	}))
	defer srv.Close()
	t.Setenv("HANREL_URL", srv.URL)
	t.Setenv("HANREL_TOKEN", "tok")
	var out, errOut bytes.Buffer
	if err := run([]string{"dns", "set", "cloudflare"}, strings.NewReader("cf-token-xyz\n"), &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "PUT /api/settings/dns cloudflare cf-token-xyz" {
		t.Fatalf("sent %q", got)
	}
	if strings.Contains(out.String()+errOut.String(), "cf-token-xyz") || !strings.Contains(out.String(), "restart hanrel serve") {
		t.Fatalf("output %q %q", out.String(), errOut.String())
	}
	for _, c := range []struct {
		args  []string
		stdin string
	}{{[]string{"dns", "set", "cloudflare"}, ""}, {[]string{"dns", "set"}, "x\n"}, {[]string{"dns", "set", "cloudflare", "extra"}, "x\n"}} {
		got = nil
		if err := run(c.args, strings.NewReader(c.stdin), io.Discard, io.Discard); !errors.Is(err, errUsage) || len(got) != 0 {
			t.Errorf("%v stdin %q: %v, sent %q", c.args, c.stdin, err, got)
		}
	}
}

// Task 17: with --tls the API serves HTTPS on loopback too. A plain http
// HANREL_URL then gets Go's non JSON 400, which must reach the user instead
// of "no error message".
func TestHTTPToTLSAPIExplains(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	defer srv.Close()
	t.Setenv("HANREL_URL", strings.Replace(srv.URL, "https://", "http://", 1))
	t.Setenv("HANREL_TOKEN", "tok")
	err := run([]string{"project", "list"}, strings.NewReader(""), io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "HTTPS") || !strings.Contains(err.Error(), "HANREL_URL=https://") {
		t.Fatalf("err = %v, want the HTTPS server message and the HANREL_URL hint", err)
	}
}

// owner create reads the password from stdin so it never appears in argv.
func TestOwnerCreateFromStdin(t *testing.T) {
	var got map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method+" "+r.URL.Path != "POST /api/setup" || r.Header.Get("Authorization") != "Bearer t" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()
	t.Setenv("HANREL_URL", srv.URL)
	t.Setenv("HANREL_TOKEN", "t")
	if err := run([]string{"owner", "create", "a@example.com", "--name", "Ada"}, strings.NewReader("correct horse battery\n"), io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got["email"] != "a@example.com" || got["name"] != "Ada" || got["password"] != "correct horse battery" {
		t.Fatalf("sent %v", got)
	}
}

// env list and env rm reach the project's primary service or the named one.
func TestEnvListAndRemovePaths(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.RequestURI())
		_, _ = io.WriteString(w, `[]`)
	}))
	defer srv.Close()
	t.Setenv("HANREL_URL", srv.URL)
	t.Setenv("HANREL_TOKEN", "t")
	for _, args := range [][]string{
		{"env", "list", "shop"}, {"env", "list", "shop", "--service", "api"},
		{"env", "rm", "shop", "KEY"}, {"env", "rm", "shop", "KEY", "--service", "api", "--preview"},
	} {
		if err := run(args, strings.NewReader(""), io.Discard, io.Discard); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	want := []string{"GET /api/projects/shop/env", "GET /api/projects/shop/services/api/env", "DELETE /api/projects/shop/env/KEY", "DELETE /api/projects/shop/services/api/env/KEY?environment=preview"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v", got)
	}
}

func TestProjectDelete(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.String())
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"name":"app","deleting":true}`)
	}))
	defer srv.Close()
	t.Setenv("HANREL_URL", srv.URL)
	t.Setenv("HANREL_TOKEN", "t")
	del := func(in string, args ...string) error {
		return run(append([]string{"project", "delete"}, args...), strings.NewReader(in), io.Discard, io.Discard)
	}
	if err := del("other\n", "app"); err == nil || len(got) != 0 {
		t.Fatalf("not confirmed: %v %v", err, got)
	}
	if err := errors.Join(del("app\n", "app"), del("", "app", "--confirm", "app", "--skip-final-backup")); err != nil {
		t.Fatal(err)
	}
	if want := []string{"DELETE /api/projects/app?confirm=app&skipFinalBackup=false", "DELETE /api/projects/app?confirm=app&skipFinalBackup=true"}; !slices.Equal(got, want) {
		t.Fatalf("got %v", got)
	}
}

// previews close names the preview by label, ID or a branch only one has, and
// deletes nothing that was not confirmed by its label.
func TestPreviewsClose(t *testing.T) {
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			_, _ = io.WriteString(w, `[{"id":"pv_1","label":"web-git-feat","branch":"feat"},{"id":"pv_2","label":"web-git-pr-6","branch":"fix"},{"id":"pv_3","label":"web-git-fix","branch":"fix"}]`)
			return
		}
		calls = append(calls, r.Method+" "+r.URL.RequestURI())
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	t.Setenv("HANREL_URL", srv.URL)
	t.Setenv("HANREL_TOKEN", "tok")
	for args, c := range map[string]struct{ in, want string }{
		"web feat":                                  {"web-git-feat\n", "DELETE /api/projects/web/previews/pv_1"},
		"web pv_2 --confirm web-git-pr-6":           {"", "DELETE /api/projects/web/previews/pv_2"},
		"web web-git-fix --confirm web-git-fix":     {"", "DELETE /api/projects/web/previews/pv_3"},
		"--box shop-git-x --confirm shop-git-x":     {"", "DELETE /api/box/previews/shop-git-x"},
		"web feat ":                                 {"yes\n", ""},
		"web fix --confirm web-git-fix":             {"", ""}, // which?
		"web nothing --confirm nothing":             {"", ""},
		"--box web shop-git-x --confirm shop-git-x": {"", ""},
	} {
		calls = nil
		err := run(append([]string{"previews", "close"}, strings.Fields(args)...), strings.NewReader(c.in), io.Discard, io.Discard)
		if got := strings.Join(calls, " "); got != c.want || (err == nil) != (c.want != "") {
			t.Errorf("%s: sent %q, %v", args, got, err)
		}
	}
}
