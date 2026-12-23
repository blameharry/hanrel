//go:build integration

package runtime

import (
	"context"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// What a failed create may leave behind goes, and frees the name. A container
// that runs, or that hanrel did not make, stays.
func TestDropCreated(t *testing.T) {
	r, id := setup(t, alpineImage)
	ctx := context.Background()
	name := "hanrel-test-" + id
	create := func(labels map[string]string) string {
		t.Helper()
		labels[testLabel] = id
		res, err := r.cli.ContainerCreate(ctx, client.ContainerCreateOptions{Name: name, Config: &container.Config{Image: alpineImage, Cmd: []string{"sleep", "30"}, Labels: labels}})
		if err != nil {
			t.Fatal(err)
		}
		return res.ID
	}
	exists := func(id string) bool {
		_, err := r.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
		return err == nil
	}
	r.dropCreated(ctx, name) // none
	c := create(map[string]string{"hanrel": "1"})
	if r.dropCreated(ctx, name); exists(c) {
		t.Fatal("the leftover holds the name")
	}
	c = create(map[string]string{"hanrel": "1"})
	if _, err := r.cli.ContainerStart(ctx, c, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	if r.dropCreated(ctx, name); !exists(c) {
		t.Fatal("removed a running container")
	}
	r.discard(ctx, c)
	c = create(map[string]string{})
	if r.dropCreated(ctx, name); !exists(c) {
		t.Fatal("removed a container that is not hanrel's")
	}
}
