//go:build integration

package runtime

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
)

// testBuildkitImage is build.buildkitImage (internal/build/pins.go); the
// build package imports this one, so it cannot be imported here.
const testBuildkitImage = "moby/buildkit:v0.35.2-rootless@sha256:0d706fe3ed5604c894881c3c2b15a15f786f90520c3e40d3954b93c03db52585"

func builderFiles(t *testing.T) (toml, subuid, subgid string) {
	t.Helper()
	dir := t.TempDir()
	toml, subuid, subgid = filepath.Join(dir, "buildkitd.toml"), filepath.Join(dir, "subuid"), filepath.Join(dir, "subgid")
	for _, p := range []string{toml, subuid, subgid} {
		if err := os.WriteFile(p, []byte("\n"), 0o644); err != nil { //nolint:gosec // fixture
			t.Fatal(err)
		}
	}
	return toml, subuid, subgid
}

func TestStartBuilderHardening(t *testing.T) {
	// A bad name errors before any API call: a zero Runtime has no client.
	for _, n := range []string{"hanrel-bk-../x", "hanrel-bk-", "hanrel-bkx-a", "other", "hanrel-bk-A"} {
		if err := (&Runtime{}).StartBuilder(t.Context(), BuilderSpec{Name: n, Image: testBuildkitImage, ConfigFile: "/a", SubUIDFile: "/b", SubGIDFile: "/c"}); err == nil {
			t.Errorf("StartBuilder(%q) accepted", n)
		}
	}

	r, id := setup(t, testBuildkitImage)
	ctx := t.Context()
	name := "hanrel-bk-itest_" + id
	t.Cleanup(func() {
		if err := r.RemoveBuilder(context.Background(), name); err != nil {
			t.Errorf("RemoveBuilder: %v", err)
		}
		if _, err := r.cli.VolumeInspect(context.Background(), name+"-state", client.VolumeInspectOptions{}); err == nil {
			t.Error("RemoveBuilder left the state volume")
		}
	})
	toml, subuid, subgid := builderFiles(t)
	spec := BuilderSpec{Name: name, Image: testBuildkitImage, ConfigFile: toml, SubUIDFile: subuid, SubGIDFile: subgid, Labels: map[string]string{testLabel: id}}
	if err := r.StartBuilder(ctx, spec); err != nil {
		t.Fatal(err)
	}
	res, err := r.cli.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c, hc := res.Container, res.Container.HostConfig
	if hc.NetworkMode != "bridge" || c.Config.User != "1000:1000" || hc.Privileged || !hc.ReadonlyRootfs {
		t.Errorf("network %q user %q privileged %v readonly rootfs %v", hc.NetworkMode, c.Config.User, hc.Privileged, hc.ReadonlyRootfs)
	}
	caps := make([]string, len(hc.CapAdd)) // Docker Desktop reports CAP_SETGID
	for i, c := range hc.CapAdd {
		caps[i] = strings.TrimPrefix(c, "CAP_")
	}
	slices.Sort(caps)
	if !slices.Equal(hc.CapDrop, []string{"ALL"}) || !slices.Equal(caps, []string{"SETGID", "SETUID"}) {
		t.Errorf("CapDrop %v CapAdd %v", hc.CapDrop, hc.CapAdd)
	}
	// The approved exception: no Docker seccomp profile, systempaths
	// unconfined (empty masked and read only paths), no no-new-privileges.
	if !slices.Equal(hc.SecurityOpt, []string{"seccomp=unconfined"}) || hc.MaskedPaths == nil || len(hc.MaskedPaths) != 0 || hc.ReadonlyPaths == nil || len(hc.ReadonlyPaths) != 0 {
		t.Errorf("SecurityOpt %q MaskedPaths %q ReadonlyPaths %q", hc.SecurityOpt, hc.MaskedPaths, hc.ReadonlyPaths)
	}
	if hc.NanoCPUs != BuilderLimits.NanoCPUs || hc.Memory != BuilderLimits.MemoryBytes || hc.MemorySwap != BuilderLimits.MemoryBytes || hc.PidsLimit == nil || *hc.PidsLimit != BuilderLimits.PIDs {
		t.Errorf("limits: cpus %d memory %d swap %d pids %v", hc.NanoCPUs, hc.Memory, hc.MemorySwap, hc.PidsLimit)
	}
	if hc.RestartPolicy.Name != "no" {
		t.Errorf("restart policy %q", hc.RestartPolicy.Name)
	}
	for _, p := range []string{"/run/user/1000", "/home/user/.local/tmp", "/tmp"} {
		if _, ok := hc.Tmpfs[p]; !ok {
			t.Errorf("no tmpfs on %s: %v", p, hc.Tmpfs)
		}
	}
	want := map[string]mount.Mount{
		"/home/user/.local/share/buildkit":           {Type: mount.TypeVolume, Source: name + "-state"},
		"/home/user/.config/buildkit/buildkitd.toml": {Type: mount.TypeBind, Source: toml, ReadOnly: true},
		"/etc/subuid": {Type: mount.TypeBind, Source: subuid, ReadOnly: true},
		"/etc/subgid": {Type: mount.TypeBind, Source: subgid, ReadOnly: true},
	}
	if len(hc.Mounts) != len(want) {
		t.Errorf("mounts %+v", hc.Mounts)
	}
	for _, m := range hc.Mounts {
		w, ok := want[m.Target]
		// Docker Desktop reports bind sources as /host_mnt/private/var/...
		if !ok || m.Type != w.Type || !strings.HasSuffix(m.Source, w.Source) || m.ReadOnly != w.ReadOnly {
			t.Errorf("mount %+v, want %+v", m, w)
		}
		if m.Type == mount.TypeVolume && (m.VolumeOptions == nil || !m.VolumeOptions.NoCopy) {
			t.Errorf("state volume without NoCopy: %+v", m)
		}
	}
	if l := c.Config.Labels; l["hanrel"] != "1" || l["hanrel.builder"] != "team" {
		t.Errorf("labels %v", l)
	}
	if hc.Binds != nil || slices.ContainsFunc(hc.Mounts, func(m mount.Mount) bool { return m.Source == "/var/run/docker.sock" }) {
		t.Errorf("binds %v", hc.Binds)
	}

	// Idempotent: the same spec reuses the container.
	if err := r.StartBuilder(ctx, spec); err != nil {
		t.Fatal(err)
	}
	again, err := r.cli.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if again.Container.ID != c.ID || again.Container.State.StartedAt != c.State.StartedAt {
		t.Errorf("second StartBuilder replaced or restarted the container")
	}
	names, err := r.Builders(ctx, "team")
	if err != nil || !slices.Contains(names, name) {
		t.Errorf("Builders(team) = %v, %v; want %s", names, err, name)
	}
	if names, err := r.Builders(ctx, "preview"); err != nil || slices.Contains(names, name) {
		t.Errorf("Builders(preview) = %v, %v", names, err)
	}

	// A changed spec (here the config file moved) recreates it.
	spec.ConfigFile, _, _ = builderFiles(t)
	if err := r.StartBuilder(ctx, spec); err != nil {
		t.Fatal(err)
	}
	moved, err := r.cli.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if moved.Container.ID == c.ID {
		t.Error("a changed spec kept the old container")
	}

	if err := r.StopBuilder(ctx, name); err != nil {
		t.Fatal(err)
	}
	if _, running, err := r.Inspect(ctx, name); err != nil || running {
		t.Errorf("after StopBuilder: running %v, %v", running, err)
	}
	if names, _ := r.Builders(ctx, ""); slices.Contains(names, name) {
		t.Errorf("Builders lists a stopped builder: %v", names)
	}
	// StopBuilder and RemoveBuilder refuse a container hanrel did not make.
	if err := r.StopBuilder(ctx, "hanrel-bk-"); err == nil {
		t.Error("StopBuilder accepted a bad name")
	}
}
