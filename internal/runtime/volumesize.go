package runtime

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"github.com/moby/moby/client"
)

// VolumesDir is where the daemon keeps volumes, on its own machine.
func (r *Runtime) VolumesDir() string { return filepath.Join(r.info.DockerRootDir, "volumes") }

// VolumeInfo is what Docker knows of a volume.
type VolumeInfo struct {
	CreatedAt time.Time
	Size      int64 // bytes, -1 if Docker does not know
	// Install and Project are its labels; "" on one from before there were any.
	Install, Project string
}

// VolumeInfos returns the volumes hanrel made, by name.
// ponytail: Docker walks every volume on the box to size them, and shares one
// walk between callers. Keep the answer for a while if that gets slow.
func (r *Runtime) VolumeInfos(ctx context.Context) (map[string]VolumeInfo, error) {
	res, err := r.cli.DiskUsage(ctx, client.DiskUsageOptions{Volumes: true, Verbose: true})
	if err != nil {
		return nil, fmt.Errorf("size of volumes: %w", err)
	}
	out := map[string]VolumeInfo{}
	for _, v := range res.Volumes.Items {
		if v.Labels["hanrel"] != "1" {
			continue
		}
		made, _ := time.Parse(time.RFC3339, v.CreatedAt) // zero if Docker does not say
		i := VolumeInfo{CreatedAt: made, Size: -1, Install: v.Labels[InstallLabel], Project: v.Labels[projectLabel]}
		if v.UsageData != nil {
			i.Size = v.UsageData.Size
		}
		out[v.Name] = i
	}
	return out, nil
}
