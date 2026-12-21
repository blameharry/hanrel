// Package egress checks that the Layer 1 egress policy (table inet
// hanrel_egress, install/egress/egress.nft) is loaded in the rootless
// Docker network namespace, and that dockerd itself runs in that namespace,
// so every build, container and daemon fetch passes it. It enters hanrel's
// own user and network namespaces with nsenter as the hanrel uid; see
// docs/privileges.md.
package egress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Version is the table comment install/egress/egress.nft sets.
const Version = "hanrel-egress v1"

// ErrMissing means builds and containers would run without the policy.
var ErrMissing = errors.New("egress policy is not loaded: user containers and builds could reach cloud metadata and private networks")

const (
	table     = "hanrel_egress"
	timeout   = 10 * time.Second
	waitDelay = 5 * time.Second
)

// NS is a rootless Docker daemon's rootlesskit state.
type NS struct{ StateDir string }

// Default is $XDG_RUNTIME_DIR/dockerd-rootless, else
// /run/user/<uid>/dockerd-rootless.
func Default() NS {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		dir = "/run/user/" + strconv.Itoa(os.Getuid())
	}
	return NS{StateDir: filepath.Join(dir, "dockerd-rootless")}
}

// Check returns nil only when dockerd shares the namespace the table is
// checked in and the table there is hanrel's, else ErrMissing with the reason.
func (n NS) Check(ctx context.Context) error {
	if err := sameNetNS("/proc", n.StateDir); err != nil {
		return err
	}
	j, err := n.list(ctx)
	if err != nil {
		return err
	}
	_, err = parse(j)
	return err
}

// list runs nft -j list table inet hanrel_egress in the rootless namespaces.
func (n NS) list(ctx context.Context) ([]byte, error) {
	pid, err := readPID(filepath.Join(n.StateDir, "child_pid"))
	if err != nil {
		return nil, err
	}
	args, err := nftArgs(n.StateDir, pid, "-j", "list", "table", "inet", table)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMissing, err)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "nsenter", args...) //nolint:gosec // G204: fixed binaries, no shell; the pid is checked to be all digits
	cmd.Env, cmd.WaitDelay = childEnv(), waitDelay
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			err = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(ee.Stderr)))
		}
		return nil, fmt.Errorf("%w: nft list table inet %s: %v", ErrMissing, table, err)
	}
	return out, nil
}

// childEnv is all nsenter sees: PATH only. hanrel's environment may hold
// secrets, and nft is run by absolute path.
func childEnv() []string {
	if v, ok := os.LookupEnv("PATH"); ok {
		return []string{"PATH=" + v}
	}
	return []string{}
}

// netTarget is the namespace the wrapper (install/egress/dockerd-egress)
// loads the table into: <stateDir>/netns when rootlesskit detaches it, else
// the rootlesskit child's own (Docker 28).
func netTarget(proc, stateDir, childPID string) string {
	if ns := filepath.Join(stateDir, "netns"); exists(ns) {
		return ns
	}
	return filepath.Join(proc, childPID, "ns", "net")
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// nftArgs is the nsenter argv that runs /usr/sbin/nft with nft's args in
// the rootless user and network namespaces, keeping the hanrel uid.
func nftArgs(stateDir, childPID string, nft ...string) ([]string, error) {
	if !digits(childPID) {
		return nil, fmt.Errorf("child pid %q is not a number", childPID)
	}
	return append([]string{
		"--user=/proc/" + childPID + "/ns/user",
		"--net=" + netTarget("/proc", stateDir, childPID),
		"--preserve-credentials", "--", "/usr/sbin/nft",
	}, nft...), nil
}

func digits(s string) bool {
	if s == "" || len(s) > 10 {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// readPID reads a pid file, which must hold only digits.
func readPID(path string) (string, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: rootlesskit and dockerd state files under the runtime dir
	if err != nil {
		return "", fmt.Errorf("%w: rootless docker is not running: %v", ErrMissing, err)
	}
	pid := strings.TrimSpace(string(b))
	if !digits(pid) {
		return "", fmt.Errorf("%w: %s holds %q, not a pid", ErrMissing, path, pid)
	}
	return pid, nil
}

// sameNetNS requires dockerd (pid in <runtime dir>/docker.pid, next to the
// state dir) to be in the namespace the table is loaded into. With a
// detached netns (Docker 29's default) dockerd stays outside it, and its own
// fetches (ADD <url>, git contexts, pulls) would skip egress_out.
func sameNetNS(proc, stateDir string) error {
	child, err := readPID(filepath.Join(stateDir, "child_pid"))
	if err != nil {
		return err
	}
	dockerd, err := readPID(filepath.Join(filepath.Dir(stateDir), "docker.pid"))
	if err != nil {
		return err
	}
	want, err := os.Stat(netTarget(proc, stateDir, child))
	if err != nil {
		return fmt.Errorf("%w: rootlesskit network namespace: %v", ErrMissing, err)
	}
	got, err := os.Stat(filepath.Join(proc, dockerd, "ns", "net"))
	if err != nil {
		return fmt.Errorf("%w: dockerd (pid %s) network namespace: %v", ErrMissing, dockerd, err)
	}
	if !os.SameFile(want, got) {
		return fmt.Errorf("%w: dockerd (pid %s) is not in the network namespace that holds the table, so its own fetches would skip it; rootlesskit must not detach the netns (DOCKERD_ROOTLESS_ROOTLESSKIT_DETACH_NETNS=false, install/egress/hanrel-egress.conf)", ErrMissing, dockerd)
	}
	return nil
}

// parse checks an nft -j listing of the table and returns the bridges in @optin.
func parse(j []byte) (optin []string, err error) {
	var doc struct {
		Nftables []struct {
			Table *struct {
				Family, Name, Comment string
			} `json:"table"`
			Chain *struct {
				Table, Name string
			} `json:"chain"`
			Set *struct {
				Table, Name string
				Elem        []json.RawMessage `json:"elem"`
			} `json:"set"`
		} `json:"nftables"`
	}
	if err := json.Unmarshal(j, &doc); err != nil {
		return nil, fmt.Errorf("%w: nft listing: %v", ErrMissing, err)
	}
	var comment, set bool
	chains := map[string]bool{}
	optin = []string{}
	for _, n := range doc.Nftables {
		switch {
		case n.Table != nil && n.Table.Family == "inet" && n.Table.Name == table:
			comment = n.Table.Comment == Version
		case n.Chain != nil && n.Chain.Table == table:
			chains[n.Chain.Name] = true
		case n.Set != nil && n.Set.Table == table && n.Set.Name == "optin":
			set = true
			for _, e := range n.Set.Elem {
				var s string
				if err := json.Unmarshal(e, &s); err != nil {
					return nil, fmt.Errorf("%w: optin element %s", ErrMissing, e)
				}
				optin = append(optin, s)
			}
		}
	}
	switch {
	case !comment:
		return nil, fmt.Errorf("%w: no table inet %s with comment %q", ErrMissing, table, Version)
	case !chains["egress_fwd"] || !chains["egress_in"] || !chains["egress_out"]:
		return nil, fmt.Errorf("%w: table inet %s lacks a chain (want egress_fwd, egress_in, egress_out)", ErrMissing, table)
	case !set:
		return nil, fmt.Errorf("%w: table inet %s has no set optin", ErrMissing, table)
	}
	return optin, nil
}
