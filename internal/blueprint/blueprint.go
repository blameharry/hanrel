// Package blueprint reads and writes hanrel.yaml, the file in a repo that
// declares a project's services. Parsing is strict: an unknown or repeated
// key, a wrong type or an invalid value is an error naming where it is.
package blueprint

import (
	"bytes"
	"cmp"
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
	MaxSize      = 256 << 10
	maxServices  = store.MaxServices
	maxDatabases = store.MaxDatabases
	maxEnv       = 1000
	maxValue     = 32 << 10
)

// File is hanrel.yaml.
type File struct {
	Databases []Database `yaml:"databases,omitempty"`
	Services  []Service  `yaml:"services"`
}

// Database declares one managed database. Its settings have the names they
// have in the API; one left out stays as it is.
type Database struct {
	Name                 string `yaml:"name"`
	Engine               string `yaml:"engine"`
	Version              string `yaml:"version,omitempty"`
	store.DatabaseChange `yaml:",inline"`
}

// Service declares one service. Its settings have the names they have in the
// API.
type Service struct {
	Name                string `yaml:"name"`
	Type                string `yaml:"type"`
	store.ServiceConfig `yaml:",inline"`
	Env                 []EnvVar `yaml:"env,omitempty"`
}

// EnvVar declares one env var, in exactly one of five ways: Value (not a
// secret: it is in the repo) with an optional PreviewValue, Sync false (set
// through the API; required in production unless PreviewOnly), Generate (hanrel
// makes a random value once per environment), FromDatabase (part of the
// address of a database of this file; in a preview, of the preview's own), or
// FromService (the same of a service of this file).
type EnvVar struct {
	Key          string  `yaml:"key"`
	Value        *string `yaml:"value,omitempty"`
	PreviewValue *string `yaml:"previewValue,omitempty"`
	Sync         *bool   `yaml:"sync,omitempty"`
	PreviewOnly  bool    `yaml:"previewOnly,omitempty"`
	Generate     bool    `yaml:"generate,omitempty"`
	FromDatabase *Ref    `yaml:"fromDatabase,omitempty"`
	FromService  *Ref    `yaml:"fromService,omitempty"`
}

// Ref names a property of a database, one of store.LinkProperties, or of a
// service, see store.CheckAddress; "" is url.
type Ref struct {
	Name     string `yaml:"name"`
	Property string `yaml:"property,omitempty"`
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
	names := map[string]bool{} // of services and databases: they share the network
	engines, types := map[string]string{}, map[string]string{}
	if len(f.Databases) > maxDatabases {
		return File{}, bad("databases: at most %d", maxDatabases)
	}
	for i, d := range f.Databases {
		if err := validate.ServiceName(d.Name); err != nil {
			return File{}, bad("databases[%d].name: %s", i, strings.Replace(reason(err), "service name", "name", 1))
		}
		if names[d.Name] {
			return File{}, bad("database %s: declared twice", d.Name)
		}
		names[d.Name], engines[d.Name] = true, d.Engine
		if _, err := store.DatabaseVersion(d.Engine, d.Version); err != nil {
			return File{}, bad("database %s: %s", d.Name, reason(err))
		}
		if err := d.On(store.DatabaseConfig{}).Validate(); err != nil {
			return File{}, bad("database %s: %s", d.Name, reason(err))
		}
	}
	for i, s := range f.Services {
		if err := validate.ServiceName(s.Name); err != nil {
			return File{}, bad("services[%d].name: %s", i, reason(err))
		}
		if names[s.Name] {
			return File{}, bad("service %s: declared twice (services and databases share their names)", s.Name)
		}
		names[s.Name], types[s.Name] = true, s.Type
		if !slices.Contains(store.ServiceTypes, s.Type) {
			return File{}, bad("service %s: type: must be one of %s", s.Name, strings.Join(store.ServiceTypes, ", "))
		}
		if err := s.Validate(s.Type); err != nil {
			return File{}, bad("service %s: %s", s.Name, reason(err))
		}
	}
	for _, s := range f.Services { // once every name is known: services may name each other
		if err := checkEnv(s.Env, engines, types); err != nil {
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
func checkEnv(env []EnvVar, databases, services map[string]string) error {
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
		for _, set := range []bool{e.Value != nil, e.Sync != nil, e.Generate, e.FromDatabase != nil, e.FromService != nil} {
			if set {
				ways++
			}
		}
		switch {
		case ways != 1:
			return fmt.Errorf("env %s: needs exactly one of value, sync: false, generate: true, fromDatabase and fromService", e.Key)
		case e.Sync != nil && *e.Sync:
			return fmt.Errorf("env %s: sync can only be false (set the value with hanrel env set)", e.Key)
		case e.PreviewOnly && e.Sync == nil:
			return fmt.Errorf("env %s: previewOnly goes with sync: false only", e.Key)
		case e.PreviewValue != nil && e.Value == nil:
			return fmt.Errorf("env %s: previewValue needs a value", e.Key)
		}
		if r := e.FromDatabase; r != nil {
			if err := store.CheckDatabaseKey(e.Key); err != nil {
				return fmt.Errorf("env %s: fromDatabase: %s", e.Key, reason(err))
			}
			if databases[r.Name] == "" {
				return fmt.Errorf("env %s: fromDatabase.name: is not under databases in this file", e.Key)
			}
			if r.Property != "" && !slices.Contains(store.LinkProperties, r.Property) {
				return fmt.Errorf("env %s: fromDatabase.property: must be one of %s", e.Key, strings.Join(store.LinkProperties, ", "))
			}
		}
		if r := e.FromService; r != nil {
			if services[r.Name] == "" {
				return fmt.Errorf("env %s: fromService.name: is not under services in this file", e.Key)
			}
			if err := store.CheckAddress(services[r.Name], cmp.Or(r.Property, "url")); err != nil {
				return fmt.Errorf("env %s: fromService: service %s: %s", e.Key, r.Name, reason(err))
			}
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

// Links returns the env vars of s that come from a database.
func (s Service) Links() map[string]store.DeclaredLink {
	out := map[string]store.DeclaredLink{}
	for _, e := range s.Env {
		if r := e.FromDatabase; r != nil {
			out[e.Key] = store.DeclaredLink{Database: r.Name, Property: cmp.Or(r.Property, "url")}
		}
	}
	return out
}

// ServiceLinks returns the env vars of s that come from a service.
func (s Service) ServiceLinks() map[string]store.DeclaredServiceLink {
	out := map[string]store.DeclaredServiceLink{}
	for _, e := range s.Env {
		if r := e.FromService; r != nil {
			out[e.Key] = store.DeclaredServiceLink{Service: r.Name, Property: cmp.Or(r.Property, "url")}
		}
	}
	return out
}

// Export writes the file that declares dbs and svcs as they are. env has the
// keys that have a value, by service ID and environment, and links the
// database links and addresses the service links by service ID. A key with a
// production value is written as sync: false, since values never leave the store
// and that value wins over a link; one with a link as fromDatabase or
// fromService; any other as previewOnly. Applying
// the file to the same project changes nothing it runs with.
func Export(svcs []store.Service, env map[string]map[string][]string, dbs []store.Database, links map[string][]store.Link, addresses map[string][]store.ServiceLink) ([]byte, error) {
	var f File
	for _, db := range dbs {
		f.Databases = append(f.Databases, Database{Name: db.Name, Engine: db.Engine, Version: db.Version, DatabaseChange: store.ChangeTo(db.Config)})
	}
	for _, svc := range svcs {
		s := Service{Name: svc.Name, Type: svc.Type, ServiceConfig: svc.Config}
		no := false
		prod := env[svc.ID][store.EnvProduction]
		keys := slices.Concat(prod, env[svc.ID][store.EnvPreview])
		slices.Sort(keys)
		linked := func(e EnvVar) {
			if !slices.Contains(prod, e.Key) {
				keys = slices.DeleteFunc(keys, func(k string) bool { return k == e.Key })
				s.Env = append(s.Env, e)
			}
		}
		for _, l := range links[svc.ID] {
			linked(EnvVar{Key: l.Key, FromDatabase: &Ref{Name: l.Database.Name, Property: l.Property}})
		}
		for _, l := range addresses[svc.ID] {
			linked(EnvVar{Key: l.Key, FromService: &Ref{Name: l.Service.Name, Property: l.Property}})
		}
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
