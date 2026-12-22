package main

import (
	"bytes"
	"encoding/json"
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
	var path, body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		path, body = r.Method+" "+r.URL.RequestURI(), string(b)
		_, _ = io.WriteString(w, `{"pr":6,"sha":"x"}`)
	}))
	defer srv.Close()
	t.Setenv("HANREL_URL", srv.URL)
	t.Setenv("HANREL_TOKEN", "tok")
	sha := strings.Repeat("a", 40)
	if err := run([]string{"previews", "approve", "web", "6", "--sha", sha}, strings.NewReader(""), io.Discard, io.Discard); err != nil || path != "POST /api/projects/web/previews/6/approve" || body != `{"sha":"`+sha+`"}` {
		t.Fatalf("%v: sent %q %q", err, path, body)
	}
	if err := run([]string{"previews", "approve", "web", "6"}, strings.NewReader(""), io.Discard, io.Discard); err != nil || body != "{}" {
		t.Fatalf("%v: sent %q", err, body)
	}
}
