// Package egress checks that the Layer 1 egress policy (table inet
// hanrel_egress, install/egress/egress.nft) is loaded in the rootless
// Docker network namespace, and that dockerd itself runs in that namespace,
// so every build, container and daemon fetch passes it. It enters hanrel's
// own user and network namespaces with nsenter as the hanrel uid; see
// docs/privileges.md.
package egress

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Version is the table comment install/egress/egress.nft sets.
const Version = "hanrel-egress v1"

// ErrMissing means builds and containers would run without the policy.
var ErrMissing = errors.New("egress policy is not loaded: user containers and builds could reach cloud metadata and private networks")

// ErrOptIn means the policy is loaded but @optin could not be updated.
var ErrOptIn = errors.New("egress opt-in not applied")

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
// checked in and the table there is exactly install/egress/egress.nft (see
// parse), else ErrMissing with the reason.
func (n NS) Check(ctx context.Context) error {
	child, err := readPID(filepath.Join(n.StateDir, "child_pid"))
	if err != nil {
		return err
	}
	if err := sameNetNS("/proc", n.StateDir, child); err != nil {
		return err
	}
	j, err := n.list(ctx, child)
	if err != nil {
		return err
	}
	_, err = parse(j)
	return err
}

// bridgeRe is a Docker user bridge interface: br- and 12 hex of the
// network ID. docker0, where build steps run, never matches.
var bridgeRe = regexp.MustCompile(`^br-[0-9a-f]{12}$`)

// SyncOptIn makes @optin hold exactly bridges, the interfaces of the
// projects that opted in to private ranges. Every name must be a project
// bridge (br-<12 hex>), so docker0 can never enter it. It reads the current
// members (refusing a table that is not install/egress/egress.nft), then
// adds and destroys one element per nft call. Both are idempotent (destroy
// needs nft 1.0.8 and Linux 6.3; Ubuntu 24.04 has 1.0.9 and 6.8), so an
// element changed under it never fails the sync. Callers serialize syncs.
// A failed add or destroy returns ErrOptIn, not ErrMissing: the policy
// itself is loaded.
func (n NS) SyncOptIn(ctx context.Context, bridges []string) error {
	for _, b := range bridges {
		if !bridgeRe.MatchString(b) {
			return fmt.Errorf("egress opt-in: %q is not a project bridge (br-<12 hex>)", b)
		}
	}
	child, err := readPID(filepath.Join(n.StateDir, "child_pid"))
	if err != nil {
		return err
	}
	j, err := n.list(ctx, child)
	if err != nil {
		return err
	}
	current, err := parse(j)
	if err != nil {
		return err
	}
	add, del := optInDiff(current, bridges)
	for _, b := range add {
		if _, err := n.nft(ctx, child, "add", "element", "inet", table, "optin", "{ "+b+" }"); err != nil {
			return fmt.Errorf("%w: %v", ErrOptIn, err)
		}
	}
	for _, b := range del {
		if _, err := n.nft(ctx, child, "destroy", "element", "inet", table, "optin", "{ "+b+" }"); err != nil {
			return fmt.Errorf("%w: %v", ErrOptIn, err)
		}
	}
	return nil
}

// optInDiff returns the names in want but not in current, and the ones in
// current but not in want, each sorted and without duplicates.
// ponytail: O(n*m) scans, fine for tens of projects; use maps if a host
// ever runs thousands.
func optInDiff(current, want []string) (add, del []string) {
	for _, b := range want {
		if !slices.Contains(current, b) && !slices.Contains(add, b) {
			add = append(add, b)
		}
	}
	for _, b := range current {
		if !slices.Contains(want, b) && !slices.Contains(del, b) {
			del = append(del, b)
		}
	}
	slices.Sort(add)
	slices.Sort(del)
	return add, del
}

// list runs nft -j list table inet hanrel_egress in the rootless namespaces
// of the rootlesskit child pid.
func (n NS) list(ctx context.Context, pid string) ([]byte, error) {
	out, err := n.nft(ctx, pid, "-j", "list", "table", "inet", table)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMissing, err)
	}
	return out, nil
}

// nft runs /usr/sbin/nft with args in the rootless namespaces of the
// rootlesskit child pid.
func (n NS) nft(ctx context.Context, pid string, nftArgv ...string) ([]byte, error) {
	args, err := nftArgs(n.StateDir, pid, nftArgv...)
	if err != nil {
		return nil, err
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
		return nil, fmt.Errorf("nft %s: %v", strings.Join(nftArgv, " "), err)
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
func sameNetNS(proc, stateDir, child string) error {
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

// expected is the nft -j listing of install/egress/egress.nft as loaded
// (captured from the rootless CI job). Regenerate it, with
// test/e2e/testdata/egress-table.txt, only with a deliberate change to
// egress.nft; the rootless e2e fails until both match the live table.
//
//go:embed egress-table.json
var expected []byte

// parse requires the listing to equal expected, apart from handles, counter
// values and the members of @optin (runtime state), so a flushed table, a
// dropped rule or a dropped set element all fail closed. It returns the
// bridges in @optin, each of which must be a project bridge (br-<12 hex>):
// anything else (docker0, a wildcard) was not put there by hanrel.
func parse(j []byte) (optin []string, err error) {
	want, _, err := canonical(expected)
	if err != nil {
		return nil, fmt.Errorf("%w: embedded ruleset: %v", ErrMissing, err)
	}
	got, optin, err := canonical(j)
	if err != nil {
		return nil, err
	}
	for i := range max(len(got), len(want)) {
		switch {
		case i >= len(got):
			return nil, fmt.Errorf("%w: table inet %s lacks %s", ErrMissing, table, want[i])
		case i >= len(want):
			return nil, fmt.Errorf("%w: table inet %s has an extra %s", ErrMissing, table, got[i])
		case got[i] != want[i]:
			return nil, fmt.Errorf("%w: table inet %s differs from %s: has %s, want %s", ErrMissing, table, Version, got[i], want[i])
		}
	}
	return optin, nil
}

// canonical turns an nft -j listing into one JSON string per object
// (table, set, chain, rule) without metainfo, handles, counter values and
// @optin's elements, which it returns.
func canonical(j []byte) (objs []string, optin []string, err error) {
	var doc struct {
		Nftables []map[string]map[string]any `json:"nftables"`
	}
	if err := json.Unmarshal(j, &doc); err != nil {
		return nil, nil, fmt.Errorf("%w: nft listing: %v", ErrMissing, err)
	}
	optin = []string{}
	for _, n := range doc.Nftables {
		if _, ok := n["metainfo"]; ok {
			continue
		}
		if set, ok := n["set"]; ok && set["table"] == table && set["name"] == "optin" {
			elems, _ := set["elem"].([]any)
			for _, e := range elems {
				s, ok := e.(string)
				if !ok || !bridgeRe.MatchString(s) {
					return nil, nil, fmt.Errorf("%w: optin element %v", ErrMissing, e)
				}
				optin = append(optin, s)
			}
			delete(set, "elem")
		}
		scrub(n)
		b, err := json.Marshal(n) // map keys marshal sorted: deterministic
		if err != nil {
			return nil, nil, err
		}
		objs = append(objs, string(b))
	}
	return objs, optin, nil
}

// scrub drops every handle and zeroes every counter in v, in place.
func scrub(v any) {
	switch v := v.(type) {
	case map[string]any:
		delete(v, "handle")
		if _, ok := v["counter"]; ok {
			v["counter"] = nil
		}
		for _, x := range v {
			scrub(x)
		}
	case map[string]map[string]any:
		for _, x := range v {
			scrub(x)
		}
	case []any:
		for _, x := range v {
			scrub(x)
		}
	}
}
