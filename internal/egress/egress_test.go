package egress

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// dropObjects keeps the listing's objects for which keep is true.
func dropObjects(t *testing.T, j []byte, keep func(obj map[string]json.RawMessage) bool) string {
	t.Helper()
	var doc struct {
		Nftables []map[string]json.RawMessage `json:"nftables"`
	}
	if err := json.Unmarshal(j, &doc); err != nil {
		t.Fatal(err)
	}
	var out []map[string]json.RawMessage
	for _, n := range doc.Nftables {
		if keep(n) {
			out = append(out, n)
		}
	}
	doc.Nftables = out
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestParse(t *testing.T) {
	ok, err := os.ReadFile("egress-table.json")
	if err != nil {
		t.Fatal(err)
	}
	optin, err := parse(ok)
	if err != nil || optin == nil || len(optin) != 0 {
		t.Fatalf("expected listing: optin %v, err %v", optin, err)
	}
	s := string(ok)
	// Runtime state is ignored: @optin members, counter values, handles.
	live := strings.Replace(s, `"type": "ifname",`, `"type": "ifname", "elem": ["br-0123456789ab", "br-ba9876543210"],`, 1)
	live = strings.Replace(live, `"packets": 0`, `"packets": 7`, 1)
	live = strings.ReplaceAll(live, `"handle": 1`, `"handle": 91`)
	if optin, err := parse([]byte(live)); err != nil || !slices.Equal(optin, []string{"br-0123456789ab", "br-ba9876543210"}) {
		t.Fatalf("live state: %v, %v", optin, err)
	}
	if !strings.Contains(s, `"packets": 0`) || !strings.Contains(s, `"handle": 1`) {
		t.Fatal("fixture lost the counters or handles this test rewrites")
	}

	nocomment, err := os.ReadFile("testdata/list-nocomment.json")
	if err != nil {
		t.Fatal(err)
	}
	rules := 0
	oneRuleGone := dropObjects(t, ok, func(n map[string]json.RawMessage) bool {
		if r, isRule := n["rule"]; isRule && strings.Contains(string(r), `"chain": "egress_fwd"`) && strings.Contains(string(r), `"@never4"`) {
			rules++
			return false
		}
		return true
	})
	if rules != 1 {
		t.Fatalf("dropped %d egress_fwd never4 rules, want 1", rules)
	}
	for name, j := range map[string]string{
		"nocomment": string(nocomment),
		"empty":     `{"nftables":[]}`,
		"not json":  `nft: No such file or directory`,
		// nft flush table inet hanrel_egress: sets and chains stay, rules go.
		"flushed":         dropObjects(t, ok, func(n map[string]json.RawMessage) bool { _, r := n["rule"]; return !r }),
		"one rule gone":   oneRuleGone,
		"never4 elem":     strings.Replace(s, `"168.63.129.16",`, ``, 1),
		"private4 elem":   strings.Replace(s, `"addr": "192.168.0.0",`, `"addr": "192.168.0.1",`, 1),
		"old comment":     strings.Replace(s, `"hanrel-egress v1"`, `"hanrel-egress v0"`, 1),
		"no fwd":          strings.Replace(s, `"egress_fwd"`, `"egress_fwx"`, 1),
		"no optin":        strings.Replace(s, `"name": "optin"`, `"name": "optix"`, 1),
		"policy drop":     strings.Replace(s, `"policy": "accept"`, `"policy": "drop"`, 1),
		"accept not deny": strings.Replace(s, `"target": "deny"`, `"target": "egress_in"`, 1),
		"other table":     strings.Replace(s, `"name": "hanrel_egress"`, `"name": "other"`, 1),
		"extra object":    strings.Replace(s, `"nftables": [`, `"nftables": [{"chain": {"family": "inet", "table": "hanrel_egress", "name": "x"}},`, 1),
	} {
		if _, err := parse([]byte(j)); !errors.Is(err, ErrMissing) {
			t.Errorf("%s: err %v, want ErrMissing", name, err)
		}
	}
}

func TestNftArgs(t *testing.T) {
	got, err := nftArgs("/run/user/1001/dockerd-rootless", "4242", "-j", "list", "table", "inet", "hanrel_egress")
	want := []string{"--user=/proc/4242/ns/user", "--net=/proc/4242/ns/net", "--preserve-credentials", "--", "/usr/sbin/nft", "-j", "list", "table", "inet", "hanrel_egress"}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("nftArgs = %q, %v\nwant %q", got, err, want)
	}
	// A detached netns (rootlesskit --detach-netns) is entered by its file.
	state := t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "netns"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := nftArgs(state, "7", "list", "tables"); err != nil || got[1] != "--net="+filepath.Join(state, "netns") {
		t.Fatalf("detached: %q, %v", got, err)
	}
	for _, pid := range []string{"42; x", "", "-1", "../1", "4242\n5"} {
		if got, err := nftArgs("/run/user/1001/dockerd-rootless", pid, "list", "tables"); err == nil {
			t.Errorf("pid %q accepted: %q", pid, got)
		}
	}
}

// fakeProc builds a /proc stand-in under dir: each pid's ns/net is a
// symlink to the file named by its namespace, as nsfs links resolve to one
// inode per namespace.
func fakeProc(t *testing.T, dir string, pids map[string]string) string {
	t.Helper()
	proc := filepath.Join(dir, "proc")
	for pid, ns := range pids {
		nsFile := filepath.Join(dir, "nsfs", ns)
		if err := os.MkdirAll(filepath.Dir(nsFile), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(nsFile, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(proc, pid, "ns"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(nsFile, filepath.Join(proc, pid, "ns", "net")); err != nil {
			t.Fatal(err)
		}
	}
	return proc
}

func write(t *testing.T, path, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

// dockerd must share the network namespace the table is checked in, else
// its own fetches (ADD <url>, git contexts, pulls) skip egress_out.
func TestSameNetNS(t *testing.T) {
	for _, c := range []struct {
		name      string
		pids      map[string]string // pid -> namespace
		child     string            // child_pid content
		dockerd   string            // docker.pid content; "" leaves it out
		detached  string            // namespace of <state>/netns; "" leaves it out
		wantError string            // "" means nil
	}{
		{name: "same", pids: map[string]string{"100": "a", "200": "a"}, child: "100", dockerd: "200\n"},
		{name: "dockerd elsewhere", pids: map[string]string{"100": "a", "200": "b"}, child: "100", dockerd: "200", wantError: "dockerd"},
		{name: "detached netns", pids: map[string]string{"100": "a", "200": "a"}, child: "100", dockerd: "200", detached: "c", wantError: "dockerd"},
		{name: "no docker.pid", pids: map[string]string{"100": "a"}, child: "100", wantError: "docker.pid"},
		{name: "bad docker.pid", pids: map[string]string{"100": "a"}, child: "100", dockerd: "1; x", wantError: "docker.pid"},
		{name: "dockerd gone", pids: map[string]string{"100": "a"}, child: "100", dockerd: "300", wantError: "dockerd"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			proc := fakeProc(t, dir, c.pids)
			state := filepath.Join(dir, "run", "dockerd-rootless")
			write(t, filepath.Join(state, "child_pid"), c.child)
			if c.dockerd != "" {
				write(t, filepath.Join(dir, "run", "docker.pid"), c.dockerd)
			}
			if c.detached != "" {
				// The detached netns file is its own namespace, not a pid's.
				write(t, filepath.Join(dir, "nsfs", c.detached), "")
				if err := os.Symlink(filepath.Join(dir, "nsfs", c.detached), filepath.Join(state, "netns")); err != nil {
					t.Fatal(err)
				}
			}
			err := sameNetNS(proc, state, c.child)
			if c.wantError == "" {
				if err != nil {
					t.Fatalf("err %v", err)
				}
				return
			}
			if !errors.Is(err, ErrMissing) || !strings.Contains(err.Error(), c.wantError) {
				t.Fatalf("err %v, want ErrMissing naming %q", err, c.wantError)
			}
		})
	}
}

func TestDefault(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1001")
	if got := Default().StateDir; got != "/run/user/1001/dockerd-rootless" {
		t.Fatalf("StateDir = %q", got)
	}
	t.Setenv("XDG_RUNTIME_DIR", "")
	if got := Default().StateDir; !strings.HasPrefix(got, "/run/user/") || !strings.HasSuffix(got, "/dockerd-rootless") {
		t.Fatalf("fallback StateDir = %q", got)
	}
}

// Check reads child_pid once and refuses anything but digits before it
// execs anything.
func TestCheckBadChildPID(t *testing.T) {
	for _, pid := range []string{"", "x", "1; reboot"} {
		state := filepath.Join(t.TempDir(), "dockerd-rootless")
		if pid != "" {
			write(t, filepath.Join(state, "child_pid"), pid)
		}
		if err := (NS{StateDir: state}).Check(context.Background()); !errors.Is(err, ErrMissing) {
			t.Errorf("child_pid %q: err %v", pid, err)
		}
	}
}

// Only br-<12 hex> names (hanrel's project bridges) may enter @optin:
// docker0, where build steps run, never can. Bad names fail before any exec.
func TestSyncOptInRejectsNames(t *testing.T) {
	state := filepath.Join(t.TempDir(), "dockerd-rootless")
	write(t, filepath.Join(state, "child_pid"), "1")
	for _, name := range []string{"docker0", "br-xyz", "br-0123456789abc", "br-0123456789AB", "br-*", "", "lo"} {
		err := NS{StateDir: state}.SyncOptIn(context.Background(), []string{"br-0123456789ab", name})
		if err == nil || errors.Is(err, ErrMissing) || !strings.Contains(err.Error(), "not a project bridge") {
			t.Errorf("%q: err %v, want a name error before any nft call", name, err)
		}
	}
}

func TestOptInDiff(t *testing.T) {
	add, del := optInDiff([]string{"br-aaaaaaaaaaaa", "br-bbbbbbbbbbbb"}, []string{"br-bbbbbbbbbbbb", "br-cccccccccccc", "br-cccccccccccc"})
	if !slices.Equal(add, []string{"br-cccccccccccc"}) || !slices.Equal(del, []string{"br-aaaaaaaaaaaa"}) {
		t.Fatalf("add %v del %v", add, del)
	}
	if add, del := optInDiff([]string{}, nil); len(add)+len(del) != 0 {
		t.Fatalf("empty: add %v del %v", add, del)
	}
}

// Check fails closed on an @optin member hanrel would never add.
func TestParseRejectsBadOptIn(t *testing.T) {
	ok, err := os.ReadFile("egress-table.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, elem := range []string{`"docker0"`, `"br-xyz"`, `"br-0123456789abc"`, `"br-*"`, `"br-0123456789ab", "eth0"`} {
		live := strings.Replace(string(ok), `"type": "ifname",`, `"type": "ifname", "elem": [`+elem+`],`, 1)
		if _, err := parse([]byte(live)); !errors.Is(err, ErrMissing) {
			t.Errorf("optin %s: err %v, want ErrMissing", elem, err)
		}
	}
}
