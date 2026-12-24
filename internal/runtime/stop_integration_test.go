//go:build integration

package runtime

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/client"
)

// Whoever stops a container that somebody else is removing already gets what they
// asked for: it is gone when Stop returns, for each of them.
func TestStopTogether(t *testing.T) {
	r, id := setup(t, alpineImage)
	ctx := context.Background()
	for i := range 10 {
		s := spec(id, alpineImage)
		s.Name, s.Port, s.StopGrace = fmt.Sprintf("%s-%d", s.Name, i), 0, time.Second
		s.Entrypoint = []string{"sleep", "60"}
		c, err := r.Run(ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				if err := r.Stop(ctx, c.ID); err != nil {
					t.Errorf("round %d: %v", i, err)
				}
				if _, err := r.cli.ContainerInspect(ctx, c.ID, client.ContainerInspectOptions{}); !cerrdefs.IsNotFound(err) {
					t.Errorf("round %d: it is still there: %v", i, err)
				}
			})
		}
		wg.Wait()
	}
}
