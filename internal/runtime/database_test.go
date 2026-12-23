//go:build integration

package runtime

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/moby/moby/client"
)

// Everything a change needs is pulled before the running server is stopped,
// the helper image too: with a registry that is down, it runs on.
func TestStartDatabasePullsFirst(t *testing.T) {
	r, id := setup(t, alpineImage, HelperImage)
	ctx := context.Background()
	name := "hanrel-test-" + id
	s := DatabaseSpec{Name: name, Image: alpineImage, User: "70:70", Entrypoint: []string{"sleep", "60"}, NewVolume: true,
		Volume: Volume{Name: name, Path: "/data"}, Limits: DefaultLimits}
	t.Cleanup(func() {
		if err := errors.Join(r.Stop(ctx, name), r.RemoveVolume(ctx, name)); err != nil {
			t.Error(err)
		}
	})
	if err := r.StartDatabase(ctx, s); err != nil {
		t.Fatal(err)
	}
	before, err := r.cli.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	old := HelperImage
	HelperImage = "127.0.0.1:1/none@sha256:" + strings.Repeat("0", 64)
	defer func() { HelperImage = old }()
	s.Limits.PIDs = 100
	if still := (*ErrStillRunning)(nil); !errors.As(r.StartDatabase(ctx, s), &still) {
		t.Fatal("a helper image that cannot be pulled did not stop the change in time")
	}
	after, err := r.cli.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil || after.Container.ID != before.Container.ID || !after.Container.State.Running {
		t.Fatalf("the running server was touched: %v", err)
	}
}
