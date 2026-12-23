// Package datatest has an in-memory data.Runner for tests that must not need
// Docker.
package datatest

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/blameharry/hanrel/internal/runtime"
)

// Exec is one command run in a container, with its whole stdin.
type Exec struct {
	Container string
	Cmd, Env  []string
	Stdin     string
}

// Runner records what a data.Manager asks of Docker. Every command succeeds,
// and a dump prints a line, unless OnExec, called without a lock held, is set.
type Runner struct {
	OnExec func(e Exec, stdout io.Writer) error
	// Disk is what a database's volume uses, in bytes; nil is 1 GiB.
	Disk func(container string) (used int64, err error)

	FailedStarts int // of StartDatabase, see Fail; read it while nothing runs

	mu          sync.Mutex
	containers  map[string]runtime.DatabaseSpec
	volumes     map[string]bool // whether it is marked as initialized
	retired     map[string]bool
	execs       []Exec
	networks    []string
	starts      int
	inspections int
	connected   map[string]string // "container network" to its aliases, comma separated
	state       map[string]string // of a container: "paused", "stopped" or "" (running)
	err         map[string]error
}

// Fail makes method ("StartDatabase", "Stop", "RemoveVolume") return err; nil
// restores it.
func (r *Runner) Fail(method string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err == nil {
		r.err = map[string]error{}
	}
	r.err[method] = err
}

func (r *Runner) EnsureNetwork(_ context.Context, name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.networks = append(r.networks, name)
	return nil
}

func (r *Runner) StartDatabase(_ context.Context, s runtime.DatabaseSpec) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.err["StartDatabase"]; err != nil {
		r.FailedStarts++
		return err
	}
	if _, ok := r.volumes[s.Volume.Name]; !ok && !s.NewVolume && s.Volume.Name != "" {
		return runtime.ErrVolumeMissing
	}
	if _, ok := r.containers[s.Name]; !ok || r.state[s.Name] == "stopped" { // a new container
		maps.DeleteFunc(r.connected, func(k, _ string) bool { return strings.HasPrefix(k, s.Name+" ") })
	}
	delete(r.state, s.Name)
	if r.containers == nil {
		r.containers, r.volumes = map[string]runtime.DatabaseSpec{}, map[string]bool{}
	}
	r.containers[s.Name] = s
	if _, ok := r.volumes[s.Volume.Name]; !ok && s.Volume.Name != "" {
		r.volumes[s.Volume.Name] = false
	}
	r.starts++
	return nil
}

// Containers returns every container.
func (r *Runner) Containers(context.Context) ([]runtime.Found, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []runtime.Found
	for name := range r.containers {
		out = append(out, runtime.Found{ID: name, Name: name, State: map[string]string{"": "running", "paused": "paused", "stopped": "exited"}[r.state[name]]})
	}
	return out, nil
}

func (r *Runner) Exec(_ context.Context, name string, s runtime.ExecSpec) error {
	e := Exec{Container: name, Cmd: s.Cmd, Env: s.Env}
	if s.Stdin != nil {
		b, err := io.ReadAll(s.Stdin)
		if err != nil {
			return err
		}
		e.Stdin = string(b)
	}
	r.mu.Lock()
	r.execs = append(r.execs, e)
	if e.Cmd[0] == "touch" {
		r.volumes[r.containers[name].Volume.Name] = true
	}
	r.mu.Unlock()
	out := s.Stdout
	if out == nil {
		out = io.Discard
	}
	if strings.HasPrefix(strings.Join(e.Cmd, " "), "sh -c du ") {
		used := int64(1 << 30)
		if r.Disk != nil {
			var err error
			if used, err = r.Disk(name); err != nil {
				return err
			}
		}
		_, err := fmt.Fprintf(out, "%d\t/data\n", used>>10)
		return err
	}
	if r.OnExec == nil {
		if cmd := strings.Join(e.Cmd, " "); e.Cmd[0] != "pg_dump" && !strings.Contains(cmd, "--rdb") {
			return nil
		}
		_, err := io.WriteString(out, "a dump of "+name)
		return err
	}
	return r.OnExec(e, out)
}

func (r *Runner) Stop(_ context.Context, name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.err["Stop"]; err != nil {
		return err
	}
	delete(r.containers, name)
	return nil
}

func (r *Runner) RemoveVolume(_ context.Context, name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.err["RemoveVolume"]; err != nil {
		return err
	}
	delete(r.volumes, name)
	return nil
}

// Running returns the spec of a container.
func (r *Runner) Running(name string) (runtime.DatabaseSpec, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.containers[name]
	return s, ok
}

// VolumeNames returns the volumes that exist, sorted.
func (r *Runner) VolumeNames(context.Context) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Sorted(maps.Keys(r.volumes)), nil
}

func (r *Runner) InspectVolume(_ context.Context, name string) (runtime.VolumeState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	marked, ok := r.volumes[name]
	switch {
	case !ok:
		return runtime.VolumeMissing, nil
	case r.retired[name]:
		return runtime.VolumeReplaced, nil
	case marked:
		return runtime.VolumeInitialized, nil
	}
	return runtime.VolumeUnmarked, nil
}

// VolumeInfos gives every volume 4096 bytes.
func (r *Runner) VolumeInfos(context.Context) (map[string]runtime.VolumeInfo, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]runtime.VolumeInfo{}
	for name := range r.volumes {
		out[name] = runtime.VolumeInfo{Size: 4096}
	}
	return out, nil
}

func (r *Runner) InspectVolumes(ctx context.Context, names []string) (map[string]runtime.VolumeState, error) {
	r.mu.Lock()
	r.inspections++
	r.mu.Unlock()
	out := map[string]runtime.VolumeState{}
	for _, name := range names {
		out[name], _ = r.InspectVolume(ctx, name)
	}
	return out, nil
}

// Starts counts the containers started, or found running as they should be.
func (r *Runner) Starts() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.starts
}

// Inspections counts the calls of InspectVolumes, each a helper container.
func (r *Runner) Inspections() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.inspections
}

// AddVolume makes a volume without the mark, as a cut off first start leaves.
func (r *Runner) AddVolume(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.volumes == nil {
		r.volumes = map[string]bool{}
	}
	r.volumes[name] = false
}

// Execs returns every command run whose argv contains word.
func (r *Runner) Execs(word string) []Exec {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Exec
	for _, e := range r.execs {
		if strings.Contains(strings.Join(e.Cmd, " "), word) {
			out = append(out, e)
		}
	}
	return out
}

func (r *Runner) ConnectNetwork(_ context.Context, name, network string, aliases ...string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.connected == nil {
		r.connected = map[string]string{}
	}
	r.connected[name+" "+network] = strings.Join(aliases, ",")
	return nil
}

func (r *Runner) DisconnectNetwork(_ context.Context, name, network string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.connected, name+" "+network)
	return nil
}

// Connected is the aliases, comma separated, a container has on a network it was connected to.
func (r *Runner) Connected(name, network string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.connected[name+" "+network]
}

func (r *Runner) RemoveNetwork(context.Context, string) error { return nil }

func (r *Runner) Pause(_ context.Context, name string) error { return r.set(name, "paused") }

func (r *Runner) Halt(_ context.Context, name string, _ time.Duration) error {
	return r.set(name, "stopped")
}

func (r *Runner) set(name, state string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state == nil {
		r.state = map[string]string{}
	}
	if r.state[name] != "stopped" {
		r.state[name] = state
	}
	return nil
}

// Inspect reports whether a container runs; a paused one does not.
func (r *Runner) Inspect(_ context.Context, name string) (runtime.Container, bool, error) {
	return runtime.Container{ID: name}, r.State(name) == "running", nil
}

// State is "running", "paused", "stopped" or "gone".
func (r *Runner) State(name string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.containers[name]; !ok {
		return "gone"
	}
	return cmp.Or(r.state[name], "running")
}

// LoseVolume makes a volume and its container vanish, as on a new box.
func (r *Runner) LoseVolume(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.volumes, name)
	delete(r.containers, name)
}

// MarkVolume marks a volume as initialized.
func (r *Runner) MarkVolume(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.volumes[name] = true
	delete(r.retired, name)
}

func (r *Runner) RetireVolume(_ context.Context, name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.retired == nil {
		r.retired = map[string]bool{}
	}
	r.retired[name], r.volumes[name] = true, false
	return nil
}

// Marked reports whether a volume exists and carries the mark of an initialized
// one.
func (r *Runner) Marked(name string) (exists, marked bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	marked, exists = r.volumes[name]
	return exists, marked
}
