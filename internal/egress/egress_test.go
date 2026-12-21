package egress

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	ok, err := os.ReadFile("testdata/list-ok.json")
	if err != nil {
		t.Fatal(err)
	}
	optin, err := parse(ok)
	if err != nil || len(optin) != 0 {
		t.Fatalf("list-ok: optin %v, err %v", optin, err)
	}
	// The real listing has no elements in optin; one with members.
	withOptin := strings.Replace(string(ok), `"type": "ifname",`, `"type": "ifname", "elem": ["br-0123456789ab", "br-ba9876543210"],`, 1)
	if optin, err := parse([]byte(withOptin)); err != nil || !slices.Equal(optin, []string{"br-0123456789ab", "br-ba9876543210"}) {
		t.Fatalf("with optin: %v, %v", optin, err)
	}
	nocomment, err := os.ReadFile("testdata/list-nocomment.json")
	if err != nil {
		t.Fatal(err)
	}
	for name, j := range map[string]string{
		"nocomment":   string(nocomment),
		"empty":       `{"nftables":[]}`,
		"not json":    `nft: No such file or directory`,
		"old comment": strings.Replace(string(ok), `"hanrel-egress v1"`, `"hanrel-egress v0"`, 1),
		"no fwd":      strings.Replace(string(ok), `"egress_fwd"`, `"egress_fwx"`, 1),
		"no in":       strings.Replace(string(ok), `"egress_in"`, `"egress_ix"`, 1),
		"no out":      strings.Replace(string(ok), `"egress_out"`, `"egress_oux"`, 1),
		"no optin":    strings.Replace(string(ok), `"name": "optin"`, `"name": "optix"`, 1),
		"other table": strings.Replace(string(ok), `"name": "hanrel_egress"`, `"name": "other"`, 1),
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
		{name: "bad child_pid", pids: map[string]string{"100": "a", "200": "a"}, child: "x", dockerd: "200", wantError: "child_pid"},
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
			err := sameNetNS(proc, state)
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
