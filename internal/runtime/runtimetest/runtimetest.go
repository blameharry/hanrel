// Package runtimetest holds test helpers for code that needs the Docker
// daemon. It does not import runtime, so runtime's own tests can use it.
package runtimetest

import (
	"encoding/json"
	"os/exec"
	"strings"
	"sync"
	"testing"
)

// securityOptions is `docker info`'s SecurityOptions, read once per test
// binary.
var securityOptions = sync.OnceValues(func() ([]string, error) {
	out, err := exec.Command("docker", "info", "--format", "{{json .SecurityOptions}}").Output()
	if err != nil {
		return nil, err
	}
	var opts []string
	return opts, json.Unmarshal(out, &opts)
})

// SkipIfBuildersBlocked skips a test that starts a rootless BuildKit builder
// container on a rootful daemon that confines containers with AppArmor
// (GitHub's ubuntu runners): Docker's default AppArmor profile denies the
// mounts rootlesskit makes, and the builder never runs with
// apparmor=unconfined (see docs/privileges.md, Build containers). Those
// tests run in the rootless CI job and on Docker Desktop (no AppArmor).
func SkipIfBuildersBlocked(t testing.TB) {
	t.Helper()
	opts, err := securityOptions()
	if err != nil {
		t.Fatalf("docker info: %v", err)
	}
	if blocked(opts) {
		t.Skip("rootful daemon with AppArmor: its default profile blocks the rootless BuildKit builder, which never runs unconfined; covered by the rootless job")
	}
}

// blocked reports a rootful daemon with AppArmor among its security options.
func blocked(opts []string) bool {
	var rootless, apparmor bool
	for _, o := range opts {
		rootless = rootless || strings.Contains(o, "name=rootless")
		apparmor = apparmor || strings.Contains(o, "name=apparmor")
	}
	return apparmor && !rootless
}
