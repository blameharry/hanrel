// Package datatest has an in-memory data.Runner for tests that must not need
// Docker.
package datatest

import (
	"context"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/blameharry/hanrel/internal/runtime"
)

// Exec is one command run in a container, with its whole stdin.
type Exec struct {
	Container string
	Cmd, Env  []string
	Stdin     string
}

// Runner records what a data.Manager asks of Docker. Every command succeeds
// and prints a line, unless OnExec, called without a lock held, is set.
type Runner struct {
	OnExec func(e Exec, stdout io.Writer) error

	mu         sync.Mutex
	containers map[string]runtime.DatabaseSpec
	volumes    map[string]bool // whether it is marked as initialized
	execs      []Exec
	networks   []string
	starts     int
	connected  map[string]string // "container network" to alias
	err        map[string]error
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
		return err
	}
	if _, ok := r.volumes[s.Volume.Name]; !ok && !s.NewVolume {
		return runtime.ErrVolumeMissing
	}
	if r.containers == nil {
		r.containers, r.volumes = map[string]runtime.DatabaseSpec{}, map[string]bool{}
	}
	r.containers[s.Name] = s
	if _, ok := r.volumes[s.Volume.Name]; !ok {
		r.volumes[s.Volume.Name] = false
	}
	r.starts++
	return nil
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
	if r.OnExec == nil {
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

// Volumes returns the volumes that exist, sorted.
func (r *Runner) Volumes(context.Context) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Sorted(maps.Keys(r.volumes)), nil
}

func (r *Runner) InspectVolume(_ context.Context, name string) (exists, marked bool, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	marked, exists = r.volumes[name]
	return exists, marked, nil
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

func (r *Runner) ConnectNetwork(_ context.Context, name, network, alias string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.connected == nil {
		r.connected = map[string]string{}
	}
	r.connected[name+" "+network] = alias
	return nil
}

func (r *Runner) DisconnectNetwork(_ context.Context, name, network string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.connected, name+" "+network)
	return nil
}

// Connected is the alias a container has on a network it was connected to.
func (r *Runner) Connected(name, network string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.connected[name+" "+network]
}

// LoseVolume makes a volume and its container vanish, as on a new box.
func (r *Runner) LoseVolume(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.volumes, name)
	delete(r.containers, name)
}
