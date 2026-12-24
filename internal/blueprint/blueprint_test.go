package blueprint

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/store"
	"github.com/blameharry/hanrel/internal/validate"
)

const full = `
services:
  - name: site
    type: web
    port: 8080
    healthPath: /healthz
    command: [node, server.js, "a b"]
    rootDir: apps/site
    dockerfile: Dockerfile.prod
    cpuMillis: 500
    memoryMB: 256
    pids: 100
    drainSeconds: 60
    diskPath: /data
    sleep: on
    nextCacheRedis: pages
    env:
      - key: LOG_LEVEL
        value: info
        previewValue: debug
      - key: WORKERS
        value: 4
      - key: STRIPE_KEY
        sync: false
      - key: SESSION_SECRET
        generate: true
  - {name: docs, type: static, publishPath: docs/dist}
  - {name: digest, type: cron, schedule: "0 6 * * *", timeoutSeconds: 60, previews: true}
  - {name: jobs, type: worker}
  - {name: api, type: private, port: 4000}
`

func TestParse(t *testing.T) {
	f, err := Parse([]byte(full))
	if err != nil {
		t.Fatal(err)
	}
	s := f.Services[0]
	want := store.ServiceConfig{Port: 8080, HealthPath: "/healthz", Command: []string{"node", "server.js", "a b"}, RootDir: "apps/site", Dockerfile: "Dockerfile.prod", CPUMillis: 500, MemoryMB: 256, PIDs: 100, DrainSeconds: 60, DiskPath: "/data", Sleep: store.SleepOn, NextCacheRedis: "pages"}
	if len(f.Services) != 5 || s.Name != "site" || !reflect.DeepEqual(s.ServiceConfig, want) || !f.Services[2].Previews || f.Services[4].Port != 4000 {
		t.Fatalf("file = %+v", f)
	}
	if got := s.Values(store.EnvProduction); !reflect.DeepEqual(got, map[string]string{"LOG_LEVEL": "info", "WORKERS": "4"}) {
		t.Fatalf("production values = %v", got)
	}
	if got := s.Values(store.EnvPreview); got["LOG_LEVEL"] != "debug" || got["WORKERS"] != "4" {
		t.Fatalf("preview values = %v", got)
	}
}

func TestParseRejects(t *testing.T) {
	svc := func(s string) string { return "services:\n  - name: x\n    type: web\n" + s }
	for name, tc := range map[string]struct{ in, says string }{
		"empty":             {"", "is empty"},
		"no services":       {"services: []", "must declare"},
		"unknown top key":   {"services: [{name: x, type: web}]\nfunctions: []", "functions"},
		"database engine":   {"databases: [{name: d, engine: mysql}]\nservices: [{name: x, type: web}]", "database d: engine"},
		"database version":  {"databases: [{name: d, engine: redis, version: 1}]\nservices: [{name: x, type: web}]", "database d: version"},
		"database limits":   {"databases: [{name: d, engine: redis, memoryMB: 1}]\nservices: [{name: x, type: web}]", "database d: memoryMB"},
		"database password": {"databases: [{name: d, engine: redis, password: x}]\nservices: [{name: x, type: web}]", "password"},
		"database twice":    {"databases: [{name: d, engine: redis}, {name: d, engine: redis}]\nservices: [{name: x, type: web}]", "database d: declared twice"},
		"shared name":       {"databases: [{name: x, engine: redis}]\nservices: [{name: x, type: web}]", "share their names"},
		"no such database":  {svc("    env: [{key: A, fromDatabase: {name: d}}]"), "not under databases"},
		"bad property":      {"databases: [{name: d, engine: redis}]\n" + svc("    env: [{key: A, fromDatabase: {name: d, property: volume}}]"), "fromDatabase.property"},
		"env three ways":    {"databases: [{name: d, engine: redis}]\n" + svc("    env: [{key: A, value: x, fromDatabase: {name: d}}]"), "exactly one"},
		"no such service":   {svc("    env: [{key: A, fromService: {name: d}}]"), "env A: fromService.name: is not under services"},
		"url of private":    {svc("    env: [{key: A, fromService: {name: p}}]") + "\n  - {name: p, type: private}", "service p: property: a private service has no public URL"},
		"port of public":    {svc("    env: [{key: A, fromService: {name: x, property: port}}]"), "must be one of url, host"},
		"worker's address":  {svc("    env: [{key: A, fromService: {name: j}}]") + "\n  - {name: j, type: worker}", "a worker has no address"},
		"database as self":  {"databases: [{name: d, engine: redis}]\n" + svc("    env: [{key: HANREL_SERVICE_URL, fromDatabase: {name: d}}]"), "what hanrel tells the service"},
		"from two places":   {svc("    env: [{key: A, value: v, fromService: {name: x}}]"), "exactly one"},
		"unknown key":       {svc("    privileged: true"), "privileged"},
		"repeated key":      {svc("    port: 1\n    port: 2"), "already"},
		"two documents":     {svc("") + "---\nservices: []", "one document"},
		"no name":           {"services: [{type: web}]", "services[0].name"},
		"bad name":          {"services: [{name: A_B, type: web}]", "services[0].name"},
		"same name":         {"services: [{name: x, type: web}, {name: x, type: worker}]", "declared twice"},
		"no type":           {"services: [{name: x}]", "service x: type"},
		"bad type":          {"services: [{name: x, type: function}]", "service x: type"},
		"shell command":     {svc("    command: node server.js"), "line"},
		"path escape":       {svc("    rootDir: ../other"), "service x: rootDir"},
		"mount":             {svc("    diskPath: /proc/sys"), "service x: diskPath"},
		"cron without when": {"services: [{name: x, type: cron}]", "schedule"},
		"worker port":       {"services: [{name: x, type: worker, port: 1}]", "port"},
		"env key":           {svc("    env: [{key: 1A, value: x}]"), "env[0].key"},
		"env twice":         {svc("    env: [{key: A, value: x}, {key: A, value: y}]"), "env A: declared twice"},
		"env no value":      {svc("    env: [{key: A}]"), "exactly one"},
		"env two ways":      {svc("    env: [{key: A, value: x, sync: false}]"), "exactly one"},
		"env sync true":     {svc("    env: [{key: A, sync: true}]"), "sync can only be false"},
		"previewOnly value": {svc("    env: [{key: A, value: x, previewOnly: true}]"), "previewOnly"},
		"env as a map":      {svc("    env: {A: x}"), "a list of entries with a key and a value"},
		"env preview only":  {svc("    env: [{key: A, sync: false, previewValue: x}]"), "previewValue"},
		"not a mapping":     {"- a\n- b", "line"},
		"too large":         {"# " + strings.Repeat("x", MaxSize), "larger than"},
		"alias bomb":        {"a: &a [x,x,x,x,x,x,x,x,x,x]\nb: &b [*a,*a,*a,*a,*a,*a,*a,*a,*a]\nservices: [*b,*b,*b]", ""},
	} {
		_, err := Parse([]byte(tc.in))
		if !errors.Is(err, validate.ErrInvalid) || !strings.Contains(err.Error(), tc.says) || !strings.Contains(err.Error(), Name) {
			t.Errorf("%s: %v, want it to say %q", name, err, tc.says)
		}
	}
	// A secret pasted in the wrong place is not repeated in the error.
	_, err := Parse([]byte(svc("    env: [{key: A, value: hunter2, generate: true}]")))
	if err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("error leaks the value: %v", err)
	}
}

// An exported file parses back to the same services, and holds no value.
func TestExportRoundTrip(t *testing.T) {
	f, err := Parse([]byte(full))
	if err != nil {
		t.Fatal(err)
	}
	var svcs []store.Service
	for _, s := range f.Services {
		svcs = append(svcs, store.Service{ID: "s_" + s.Name, Name: s.Name, Type: s.Type, Config: s.ServiceConfig})
	}
	out, err := Export(svcs, map[string]map[string][]string{"s_site": {store.EnvProduction: {"B", "A"}, store.EnvPreview: {"B", "C"}}}, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	back, err := Parse(out)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for i, s := range back.Services {
		if s.Name != svcs[i].Name || s.Type != svcs[i].Type || !reflect.DeepEqual(s.ServiceConfig, svcs[i].Config) {
			t.Errorf("service %d = %+v, want %+v", i, s, svcs[i])
		}
	}
	if env := back.Services[0].Env; len(env) != 3 || env[1].PreviewOnly || !env[2].PreviewOnly || env[2].Key != "C" || env[0].Key != "A" || env[0].Sync == nil || *env[0].Sync || env[0].Value != nil {
		t.Errorf("env = %+v", env)
	}
	if strings.Contains(string(out), "cpuMillis: 0") || strings.Contains(string(out), `""`) {
		t.Errorf("defaults are spelled out:\n%s", out)
	}
}
