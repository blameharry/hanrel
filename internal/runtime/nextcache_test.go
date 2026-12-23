//go:build integration

package runtime

import (
	"context"
	"slices"
	"testing"

	"github.com/moby/moby/client"
)

// Only an image that asks for it gets the cache volume; the containers of an
// overlap share it, and a disk in its place wins.
func TestNextCache(t *testing.T) {
	r, id := setup(t, alpineImage)
	ctx := context.Background()
	s := spec(id, alpineImage)
	s.Port, s.Entrypoint, s.CacheVolume = 0, []string{"sleep", "60"}, "hanrel-test-next-"+id
	mounts := func(s RunSpec) (string, bool, []string) {
		t.Helper()
		c, err := r.Run(ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { r.discard(ctx, c.ID) })
		res, err := r.cli.ContainerInspect(ctx, c.ID, client.ContainerInspectOptions{})
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, m := range res.Container.Mounts {
			names = append(names, m.Name+":"+m.Destination)
		}
		return c.ID, slices.Contains(res.Container.Config.Env, nextCacheEnv), names
	}
	base, env, got := mounts(s)
	if env || len(got) != 0 {
		t.Fatalf("an image without the label: %v %v", env, got)
	}

	img := "hanrel-test/next-" + id + ":1"
	if _, err := r.cli.ContainerCommit(ctx, base, client.ContainerCommitOptions{Reference: img, Changes: []string{"LABEL " + NextCacheLabel + "=1"}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = r.cli.ImageRemove(ctx, img, client.ImageRemoveOptions{Force: true})
		_, _ = r.cli.VolumeRemove(ctx, s.CacheVolume, client.VolumeRemoveOptions{Force: true})
	})
	s.Image = img
	want := []string{s.CacheVolume + ":" + NextCachePath}
	var last string
	for _, n := range []string{"-a", "-b"} { // both at once
		x := s
		x.Name += n
		if last, env, got = mounts(x); !env || !slices.Equal(got, want) {
			t.Fatalf("mounts = %v, env %v, want %v", got, env, want)
		}
	}
	if ok, err := r.exec(ctx, last, []string{"sh", "-c", "test $(stat -c %a " + NextCachePath + ") = 777"}); err != nil || !ok {
		t.Fatalf("the cache is not writable by the image's user: %v", err)
	}
	x := s
	x.Name += "-c"
	x.Volume = &Volume{Name: "hanrel-test-" + id, Path: NextCachePath}
	t.Cleanup(func() { _, _ = r.cli.VolumeRemove(ctx, x.Volume.Name, client.VolumeRemoveOptions{Force: true}) })
	if _, env, got = mounts(x); env || !slices.Equal(got, []string{x.Volume.Name + ":" + NextCachePath}) {
		t.Fatalf("with a disk in its place: %v %v", env, got)
	}
}
