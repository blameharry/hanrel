package runtime

import "github.com/moby/moby/api/types/container"

// logLimit bounds what a container's output takes of the box's disk, 30 MB:
// Docker keeps all of it otherwise, and a full disk stops everything. Every
// container hanrel creates has it, whatever the daemon's own default is.
func logLimit() container.LogConfig {
	return container.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "10m", "max-file": "3"}}
}
