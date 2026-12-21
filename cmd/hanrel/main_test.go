package main

import (
	"slices"
	"strings"
	"testing"
)

func TestRuntimeCheck(t *testing.T) {
	for _, c := range []struct {
		goos         string
		rootless     bool
		seccomp      string
		allowRootful bool
		wantErr      bool
		wantWarn     bool
	}{
		{"linux", true, "builtin", false, false, false},
		{"linux", true, "/etc/docker/seccomp.json", false, false, false},
		{"linux", false, "builtin", false, true, false},
		{"linux", true, "unconfined", false, true, false},
		{"linux", true, "", false, true, false},
		{"linux", false, "builtin", true, false, true},
		{"linux", true, "unconfined", true, false, true},
		{"darwin", false, "unconfined", false, false, true},
		{"darwin", true, "builtin", false, false, false},
	} {
		warn, err := runtimeCheck(c.goos, c.rootless, c.seccomp, c.allowRootful)
		if (err != nil) != c.wantErr || (warn != "") != c.wantWarn {
			t.Errorf("%+v: warn %q, err %v", c, warn, err)
		}
		if err != nil && !strings.Contains(err.Error(), "--allow-rootful") {
			t.Errorf("%+v: error does not name the override: %v", c, err)
		}
	}
}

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
