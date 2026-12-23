// Package blueprint reads and writes hanrel.yaml, the file in a repo that
// declares a project's services. Parsing is strict: an unknown or repeated
// key, a wrong type or an invalid value is an error naming where it is.
package blueprint

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/blameharry/hanrel/internal/store"
	"github.com/blameharry/hanrel/internal/validate"
)

// Name is the file's path in the repo.
const Name = "hanrel.yaml"

const (
	// MaxSize is the most hanrel reads of the file.
	MaxSize     = 256 << 10
	maxServices = store.MaxServices
	maxEnv      = 1000
	maxValue    = 32 << 10
)

// File is hanrel.yaml.
type File struct {
	Services []Service `yaml:"services"`
}

// Service declares one service. Its settings have the names they have in the
// API.
type Service struct {
	Name                string `yaml:"name"`
	Type                string `yaml:"type"`
	store.ServiceConfig `yaml:",inline"`
	Env                 []EnvVar `yaml:"env,omitempty"`
}

// EnvVar declares one env var, in exactly one of three ways: Value (not a
// secret: it is in the repo) with an optional PreviewValue, Sync false (set
// through the API; required in production unless PreviewOnly), or Generate (hanrel makes a
// random value once per environment).
type EnvVar struct {
	Key          string  `yaml:"key"`
	Value        *string `yaml:"value,omitempty"`
	PreviewValue *string `yaml:"previewValue,omitempty"`
	Sync         *bool   `yaml:"sync,omitempty"`
	PreviewOnly  bool    `yaml:"previewOnly,omitempty"`
	Generate     bool    `yaml:"generate,omitempty"`
}

func bad(format string, args ...any) error {
	return fmt.Errorf("%w: %s: %s", validate.ErrInvalid, Name, fmt.Sprintf(format, args...))
}

// Parse reads and checks a whole file.
func Parse(data []byte) (File, error) {
	if len(data) > MaxSize {
		return File{}, bad("larger than %d bytes", MaxSize)
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var f File
	if err := dec.Decode(&f); errors.Is(err, io.EOF) {
		return File{}, bad("is empty")
	} else if err != nil {
		return File{}, bad("%s", plainErr(err))
	}
	if err := dec.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return File{}, bad("must hold one document")
	}
	if len(f.Services) == 0 || len(f.Services) > maxServices {
		return File{}, bad("services: must declare 1 to %d services", maxServices)
	}
	names := map[string]bool{}
	for i, s := range f.Services {
		if err := validate.ServiceName(s.Name); err != nil {
			return File{}, bad("services[%d].name: %s", i, reason(err))
		}
		if names[s.Name] {
			return File{}, bad("service %s: declared twice", s.Name)
		}
		names[s.Name] = true
		if !slices.Contains(store.ServiceTypes, s.Type) {
			return File{}, bad("service %s: type: must be one of %s", s.Name, strings.Join(store.ServiceTypes, ", "))
		}
		if err := s.Validate(s.Type); err != nil {
			return File{}, bad("service %s: %s", s.Name, reason(err))
		}
		if err := checkEnv(s.Env); err != nil {
			return File{}, bad("service %s: %s", s.Name, err)
		}
	}
	return f, nil
}

var goTypes = strings.NewReplacer(
	"[]blueprint.Service", "a list of services", "[]blueprint.EnvVar", "a list of entries with a key and a value",
	"blueprint.Service", "a service", "blueprint.EnvVar", "an env entry with a key and a value", "blueprint.File", "the file",
	"[]string", "a list of strings", "yaml: ", "", "unmarshal errors:\n  ", "", "\n  ", "; ")

// plainErr is a YAML error without the names of Go types.
func plainErr(err error) string { return goTypes.Replace(err.Error()) }

// reason is err without the shared "invalid input: " prefix.
func reason(err error) string {
	return strings.ReplaceAll(err.Error(), validate.ErrInvalid.Error()+": ", "")
}

// checkEnv names a bad entry by its key, never its value: people paste
// secrets where they do not belong.
func checkEnv(env []EnvVar) error {
	if len(env) > maxEnv {
		return fmt.Errorf("env: at most %d entries", maxEnv)
	}
	seen := map[string]bool{}
	for i, e := range env {
		if err := validate.EnvKey(e.Key); err != nil {
			return fmt.Errorf("env[%d].key: %s", i, reason(err))
		}
		if seen[e.Key] {
			return fmt.Errorf("env %s: declared twice", e.Key)
		}
		seen[e.Key] = true
		ways := 0
		for _, set := range []bool{e.Value != nil, e.Sync != nil, e.Generate} {
			if set {
				ways++
			}
		}
		switch {
		case ways != 1:
			return fmt.Errorf("env %s: needs exactly one of value, sync: false and generate: true", e.Key)
		case e.Sync != nil && *e.Sync:
			return fmt.Errorf("env %s: sync can only be false (set the value with hanrel env set)", e.Key)
		case e.PreviewOnly && e.Sync == nil:
			return fmt.Errorf("env %s: previewOnly goes with sync: false only", e.Key)
		case e.PreviewValue != nil && e.Value == nil:
			return fmt.Errorf("env %s: previewValue needs a value", e.Key)
		}
		for _, v := range []*string{e.Value, e.PreviewValue} {
			if v != nil && (len(*v) > maxValue || strings.ContainsRune(*v, 0)) {
				return fmt.Errorf("env %s: at most %d bytes, without NUL", e.Key, maxValue)
			}
		}
	}
	return nil
}

// Values returns the values the file itself gives s in one environment.
func (s Service) Values(environment string) map[string]string {
	out := map[string]string{}
	for _, e := range s.Env {
		switch {
		case e.PreviewValue != nil && environment == store.EnvPreview:
			out[e.Key] = *e.PreviewValue
		case e.Value != nil:
			out[e.Key] = *e.Value
		}
	}
	return out
}

// Export writes the file that declares svcs as they are. env has the keys that
// have a value, by service ID and environment. Each is written as sync: false,
// since values never leave the store, and as previewOnly if production has
// none. Applying the file to the same project changes nothing it runs with.
func Export(svcs []store.Service, env map[string]map[string][]string) ([]byte, error) {
	var f File
	for _, svc := range svcs {
		s := Service{Name: svc.Name, Type: svc.Type, ServiceConfig: svc.Config}
		no := false
		prod := env[svc.ID][store.EnvProduction]
		keys := slices.Concat(prod, env[svc.ID][store.EnvPreview])
		slices.Sort(keys)
		for _, k := range slices.Compact(keys) {
			s.Env = append(s.Env, EnvVar{Key: k, Sync: &no, PreviewOnly: !slices.Contains(prod, k)})
		}
		f.Services = append(f.Services, s)
	}
	var b bytes.Buffer
	b.WriteString("# hanrel.yaml, exported by hanrel. Values of env vars are not exported:\n# they stay in hanrel, and sync: false says so.\n")
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	if err := errors.Join(enc.Encode(f), enc.Close()); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}
