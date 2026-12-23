package runtime

import (
	"context"
	"fmt"
	"strings"

	"github.com/moby/moby/api/types/mount"
)

const (
	// NextCacheLabel is set to 1 by hanrel's Next.js template: such an image
	// gets the service's cache volume at NextCachePath.
	NextCacheLabel = "hanrel.next-cache"
	// NextCachePath is where the cache volume is mounted.
	NextCachePath = "/hanrel-cache"
	nextCacheEnv  = "HANREL_NEXT_CACHE=" + NextCachePath
)

// nextCache mounts s.CacheVolume if the image asks for one. Unlike a disk, the
// containers of a deploy's overlap share it: hanrel's cache handler in the
// image is made for that. A service whose disk is in the way gets none, and
// Next then caches inside the container.
func (r *Runtime) nextCache(ctx context.Context, s RunSpec) (*mount.Mount, error) {
	if s.CacheVolume == "" || s.Volume != nil && overlaps(s.Volume.Path, NextCachePath) {
		return nil, nil
	}
	img, err := r.cli.ImageInspect(ctx, s.Image)
	if err != nil {
		return nil, fmt.Errorf("inspect image: %w", err)
	}
	if img.Config == nil || img.Config.Labels[NextCacheLabel] != "1" {
		return nil, nil
	}
	if err := r.ensureVolume(ctx, s.CacheVolume, s.Project, nil); err != nil {
		return nil, err
	}
	return &mount.Mount{Type: mount.TypeVolume, Source: s.CacheVolume, Target: NextCachePath, VolumeOptions: &mount.VolumeOptions{NoCopy: true}}, nil
}

// overlaps reports whether one of two clean absolute paths contains the other.
func overlaps(a, b string) bool {
	return strings.HasPrefix(a+"/", b+"/") || strings.HasPrefix(b+"/", a+"/")
}
