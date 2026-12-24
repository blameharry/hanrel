package build

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/validate"
)

func nodePlan(t *testing.T) []byte {
	t.Helper()
	p, err := os.ReadFile("testdata/railpack-plan-node.json")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func decodePlan(t *testing.T, p []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(p, &m); err != nil {
		t.Fatalf("output does not parse: %v\n%s", err, p)
	}
	return m
}

// images collects every "image" string anywhere in v.
func images(v any) []string {
	var out []string
	switch v := v.(type) {
	case map[string]any:
		for k, x := range v {
			if s, ok := x.(string); ok && k == "image" {
				out = append(out, s)
			}
			out = append(out, images(x)...)
		}
	case []any:
		for _, x := range v {
			out = append(out, images(x)...)
		}
	}
	return out
}

func steps(t *testing.T, m map[string]any) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, s := range m["steps"].([]any) {
		out = append(out, s.(map[string]any))
	}
	return out
}

func TestPostProcessPinsRailpackImages(t *testing.T) {
	in := nodePlan(t)
	// Task 1: deploy.base and deploy.inputs can name images too.
	m := decodePlan(t, in)
	deploy := m["deploy"].(map[string]any)
	deploy["base"] = map[string]any{"image": "ghcr.io/railwayapp/railpack-runtime:mise-2026.12.3"}
	deploy["inputs"] = append(deploy["inputs"].([]any), map[string]any{"image": "ghcr.io/railwayapp/railpack-builder:mise-2026.12.3", "include": []any{"/x"}})
	in, _ = json.Marshal(m)

	out, err := postProcess(in, "proj-a")
	if err != nil {
		t.Fatal(err)
	}
	got := decodePlan(t, out)
	imgs := images(got)
	if len(imgs) != 4 {
		t.Fatalf("want 4 images (2 steps, deploy base, deploy input), got %v", imgs)
	}
	pinned := slices.Collect(maps.Values(railpackImages))
	for _, img := range imgs {
		if !strings.Contains(img, "@sha256:") || !slices.Contains(pinned, img) {
			t.Errorf("image %q is not a railpackImages value", img)
		}
	}
	for k := range decodePlan(t, in) {
		if _, ok := got[k]; !ok {
			t.Errorf("top level key %q dropped", k)
		}
	}
}

func TestPostProcessUnknownRailpackTag(t *testing.T) {
	for _, where := range []string{"step", "deploy.base", "deploy.inputs"} {
		m := decodePlan(t, nodePlan(t))
		bad := map[string]any{"image": "ghcr.io/railwayapp/railpack-builder:mise-0.0.0"}
		deploy := m["deploy"].(map[string]any)
		switch where {
		case "step":
			steps(t, m)[0]["inputs"] = []any{bad}
		case "deploy.base":
			deploy["base"] = bad
		case "deploy.inputs":
			deploy["inputs"] = []any{bad}
		}
		in, _ := json.Marshal(m)
		_, err := postProcess(in, "proj-a")
		want := "railpack image ghcr.io/railwayapp/railpack-builder:mise-0.0.0 has no recorded digest (pins.go)"
		if err == nil || err.Error() != want {
			t.Errorf("%s: err %v, want %q", where, err, want)
		}
	}
}

func TestPostProcessThirdPartyImagePassThrough(t *testing.T) {
	m := decodePlan(t, nodePlan(t))
	steps(t, m)[0]["inputs"] = []any{map[string]any{"image": "debian:12"}}
	in, _ := json.Marshal(m)
	out, err := postProcess(in, "proj-a")
	if err != nil {
		t.Fatal(err)
	}
	if got := steps(t, decodePlan(t, out))[0]["inputs"].([]any)[0].(map[string]any)["image"]; got != "debian:12" {
		t.Errorf("image %v, want debian:12", got)
	}
}

// Railpack builds get no project env (owner ruling): the argv carries no
// --secret and no env key or value, and the processed plan has no secrets
// anywhere, even when the plan or a repo railpack.json names some.
func TestRailpackBuildGetsNoEnv(t *testing.T) {
	env := map[string]string{"API_KEY": "s3cr3t-value", "DB_URL": "postgres://u:pw@db/x"} //nolint:gosec // G101: fake test values
	var log strings.Builder
	ids, values, err := secretEnv(buildEnv(KindRailpack, env, &log))
	if err != nil || len(values) != 0 {
		t.Fatal(err)
	}
	r := Request{CacheKey: "proj-a", SecretsHash: "abc123", Env: env}
	args := buildxArgs("default", "hanrel/x:1", "/gen/plan.json", "/src", ids, railpackArgs(r)...)
	for _, a := range args {
		for _, bad := range []string{"--secret", "secrets-hash", "API_KEY", "DB_URL", "s3cr3t-value", "pw@db"} {
			if strings.Contains(a, bad) {
				t.Errorf("argv has %q: %v", bad, args)
			}
		}
	}
	if !strings.Contains(log.String(), "API_KEY, DB_URL are available to the running app, not during Railpack builds") || strings.Contains(log.String(), "s3cr3t") || strings.Contains(log.String(), "pw@db") {
		t.Errorf("skip log line %q: want the keys, never the values", log.String())
	}
	if got := buildEnv(KindNext, env, &log); !reflect.DeepEqual(got, env) {
		t.Errorf("Next build env %v, want the project env", got)
	}

	log.Reset()
	if buildEnv(KindRailpack, map[string]string{"HANREL_ENV": "preview"}, &log); log.Len() != 0 {
		t.Errorf("hanrel's own variables are reported as skipped: %q", log.String())
	}

	m := decodePlan(t, nodePlan(t))
	m["secrets"] = []any{"API_KEY"}
	for _, st := range steps(t, m) {
		st["secrets"] = []any{"*"}
	}
	in, _ := json.Marshal(m)
	out, err := postProcess(in, "proj-a")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "API_KEY") || strings.Contains(string(out), `"*"`) {
		t.Errorf("processed plan names a secret:\n%s", out)
	}
	got := decodePlan(t, out)
	if !reflect.DeepEqual(got["secrets"], []any{}) {
		t.Errorf("secrets %v, want []", got["secrets"])
	}
	for _, st := range steps(t, got) {
		if !reflect.DeepEqual(st["secrets"], []any{}) {
			t.Errorf("step %v secrets %v, want []", st["name"], st["secrets"])
		}
	}
	bad := `{"steps":[{"name":"build","secrets":"API_KEY"}]}`
	if out, err := postProcess([]byte(bad), "proj-a"); err != nil || strings.Contains(string(out), "API_KEY") {
		t.Errorf("string secrets: %v %s", err, out)
	}
}

// The frontend's cache-key only names cache mounts; BuildKit's layer key
// ignores mount ids. Every step must carry the project so two projects with
// identical inputs never share a layer.
func TestPostProcessCacheKeyInEveryStep(t *testing.T) {
	out, err := postProcess(nodePlan(t), "proj-a")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range steps(t, decodePlan(t, out)) {
		vars, _ := s["variables"].(map[string]any)
		if vars["HANREL_CACHE_KEY"] != "proj-a" {
			t.Errorf("step %v variables %v, want HANREL_CACHE_KEY=proj-a", s["name"], vars)
		}
	}
	if _, err := postProcess(nodePlan(t), "Bad Key"); err == nil {
		t.Error("invalid cache key accepted")
	}
}

func TestPostProcessExcludesGit(t *testing.T) {
	out, err := postProcess(nodePlan(t), "proj-a")
	if err != nil {
		t.Fatal(err)
	}
	if ex, _ := decodePlan(t, out)["exclude"].([]any); !slices.Contains(ex, any(".git")) || !slices.Contains(ex, any("node_modules")) {
		t.Errorf("exclude %v, want node_modules and .git", ex)
	}
}

// The image goes through one last step, whole, and keeps the environment it had:
// the frontend takes that from the steps named among the deploy's inputs.
func TestPostProcessDropsFileCapabilities(t *testing.T) {
	before := decodePlan(t, nodePlan(t))["deploy"].(map[string]any)
	out, err := postProcess(nodePlan(t), "proj-a")
	if err != nil {
		t.Fatal(err)
	}
	got := decodePlan(t, out)
	all := steps(t, got)
	step := all[len(all)-1]
	if want := append([]any{before["base"]}, before["inputs"].([]any)...); step["name"] != fileCapsStep || !reflect.DeepEqual(step["inputs"], want) {
		t.Fatalf("the last step is %v with inputs %v, want %v", step["name"], step["inputs"], want)
	}
	if cmds := step["commands"].([]any); len(cmds) != 1 || cmds[0].(map[string]any)["cmd"] != fileCapsCmd {
		t.Fatalf("commands %v", cmds)
	}
	deploy := got["deploy"].(map[string]any)
	in, _ := deploy["inputs"].([]any)
	if !reflect.DeepEqual(deploy["base"], map[string]any{"step": fileCapsStep}) || len(in) != 1 || in[0].(map[string]any)["step"] != fileCapsStep || in[0].(map[string]any)["include"] == nil {
		t.Fatalf("deploy from %v and %v", deploy["base"], in)
	}
	if deploy["startCommand"] != before["startCommand"] || !reflect.DeepEqual(deploy["variables"], before["variables"]) {
		t.Fatalf("deploy changed otherwise: %v", deploy)
	}

	// A repo's railpack.json cannot take the step's place.
	m := decodePlan(t, nodePlan(t))
	steps(t, m)[0]["Name"] = fileCapsStep
	delete(steps(t, m)[0], "name")
	raw, _ := json.Marshal(m)
	if _, err := postProcess(raw, "proj-a"); err == nil {
		t.Fatal("a plan with a step of that name was accepted")
	}
}

func TestPostProcessRejectsMalformed(t *testing.T) {
	for name, p := range map[string]string{
		"not json":          `{`,
		"steps not a list":  `{"steps":{}}`,
		"step not a map":    `{"steps":[1]}`,
		"variables not map": `{"steps":[{"name":"x","variables":[]}]}`,
		"image not string":  `{"steps":[{"inputs":[{"image":1}]}]}`,
	} {
		if _, err := postProcess([]byte(p), "proj-a"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestRailpackCacheKeyPassed(t *testing.T) {
	args := buildxArgs("default", "hanrel/x:1", "/gen/plan.json", "/src", nil, railpackArgs(Request{CacheKey: "proj-a"})...)
	for _, want := range []string{"cache-key=proj-a", "BUILDKIT_SYNTAX=" + railpackFrontend} {
		if i := slices.Index(args, want); i < 1 || args[i-1] != "--build-arg" {
			t.Errorf("args %v lack --build-arg %s", args, want)
		}
	}
	for _, a := range args {
		if strings.Contains(a, "github-token") {
			t.Errorf("args pass a github token: %v", args)
		}
	}
}

func TestPlannerSpec(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "leak")
	const id = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	s := plannerSpec(id, "/s", "/o", false)
	if !reflect.DeepEqual(s.Env, []string{"HOME=/root"}) {
		t.Errorf("Env %v", s.Env)
	}
	if !reflect.DeepEqual(s.Binds, []string{"/s:/src:ro", "/o:/out:rw"}) {
		t.Errorf("Binds %v", s.Binds)
	}
	if !reflect.DeepEqual(s.Cmd, []string{"prepare", "/src", "--plan-out", "/out/plan.json", "--info-out", "/out/info.json"}) {
		t.Errorf("Cmd %v", s.Cmd)
	}
	if s.Image != id {
		t.Errorf("Image %q, want the recorded image ID %q", s.Image, id)
	}
	// Task 1 findings: mise needs the network (behind the egress table) and a
	// writable /tmp/railpack that keeps the baked, checked mise; no tmpfs.
	if s.Network != "bridge" || !s.WritableRootfs || s.Tmpfs != nil {
		t.Errorf("Network %q WritableRootfs %v Tmpfs %v", s.Network, s.WritableRootfs, s.Tmpfs)
	}
}

func TestPlannerTag(t *testing.T) {
	tag := plannerTag()
	if !strings.HasPrefix(tag, "hanrel-internal/railpack-planner:"+RailpackVersion+"-") || len(tag) != len("hanrel-internal/railpack-planner:"+RailpackVersion+"-")+12 {
		t.Errorf("plannerTag %q", tag)
	}
}

func TestPlannerErrors(t *testing.T) {
	info := []byte(`{"success":false,"logs":[{"Level":"info","Msg":"ok"},{"Level":"error","Msg":"No start command was found"}]}`)
	if got := plannerErrors(info); got != "No start command was found" {
		t.Errorf("plannerErrors %q", got)
	}
	if got := plannerErrors([]byte(`{`)); got != "" {
		t.Errorf("bad json gave %q", got)
	}
	long := strings.Repeat("x", 10000)
	if got := plannerErrors([]byte(`{"logs":[{"Level":"error","Msg":"` + long + `"}]}`)); len(got) > 600 {
		t.Errorf("message not capped: %d bytes", len(got))
	}
}

func TestCapWriter(t *testing.T) {
	var buf strings.Builder
	w := &capWriter{w: &buf, left: 5}
	for _, s := range []string{"abc", "defgh", "ij"} {
		if n, err := w.Write([]byte(s)); n != len(s) || err != nil {
			t.Fatalf("Write %q: %d %v", s, n, err)
		}
	}
	if got := buf.String(); !strings.HasPrefix(got, "abcde") || !strings.Contains(got, "truncated") || strings.Count(got, "truncated") != 1 {
		t.Errorf("got %q", got)
	}
}

// The frontend decodes with encoding/json, which matches keys
// case-insensitively (strings.EqualFold, including U+017F and U+212A): every
// key hanrel reads or writes is matched the same way and canonicalized.
func TestPostProcessMixedCaseKeys(t *testing.T) {
	const tagged = "ghcr.io/railwayapp/railpack-builder:mise-2026.12.3"
	plan := `{
	  "Steps": [
	    {"NAME": "install", "Inputs": [{"Image": "` + tagged + `"}], "Secrets": ["*"], "Variables": {"X": "1"},
	     "Commands": [{"src": "/a", "dest": "/b", "IMAGE": "` + tagged + `"}]},
	    {"name": "build", "inputs": [{"ımage": "debian:12"}], "ſecrets": ["API_KEY"]}
	  ],
	  "DEPLOY": {"Base": {"Image": "` + tagged + `"}, "Inputs": [{"image": "` + tagged + `"}]},
	  "Exclude": ["node_modules"],
	  "SECRETS": ["OLD"]
	}`
	out, err := postProcess([]byte(plan), "proj-a")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), `"`+tagged+`"`) {
		t.Errorf("a tag-only railpack image survived:\n%s", out)
	}
	for _, k := range []string{`"Steps"`, `"Image"`, `"IMAGE"`, `"Secrets"`, `"SECRETS"`, `"DEPLOY"`, `"Exclude"`, `"Variables"`, `"ſecrets"`, `"Inputs"`, `"Base"`, `"Commands"`} {
		if strings.Contains(string(out), k) {
			t.Errorf("non-canonical key %s left in output:\n%s", k, out)
		}
	}
	m := decodePlan(t, out)
	if !reflect.DeepEqual(m["secrets"], []any{}) {
		t.Errorf("secrets %v", m["secrets"])
	}
	st := steps(t, m)
	if !reflect.DeepEqual(st[0]["secrets"], []any{}) || !reflect.DeepEqual(st[1]["secrets"], []any{}) {
		t.Errorf("step secrets %v %v", st[0]["secrets"], st[1]["secrets"])
	}
	if v := st[0]["variables"].(map[string]any); v["HANREL_CACHE_KEY"] != "proj-a" || v["X"] != "1" {
		t.Errorf("variables %v", v)
	}
	if ex := m["exclude"].([]any); !slices.Contains(ex, any(".git")) || !slices.Contains(ex, any("node_modules")) {
		t.Errorf("exclude %v", ex)
	}
	// "ımage" (dotless i) does not fold to "image": left alone, as the frontend does.
	if in := st[1]["inputs"].([]any)[0].(map[string]any); in["ımage"] != "debian:12" {
		t.Errorf("input %v", in)
	}
}

func TestPostProcessDuplicateFoldedKeys(t *testing.T) {
	for name, p := range map[string]string{ //nolint:gosec // G101: plan JSON fixtures, no credentials.
		"image":     `{"steps":[{"inputs":[{"image":"debian:12","Image":"ghcr.io/railwayapp/railpack-builder:x"}]}]}`,
		"steps":     `{"steps":[],"Steps":[{"inputs":[{"image":"ghcr.io/railwayapp/railpack-builder:x"}]}]}`,
		"secrets":   `{"steps":[{"name":"build","secrets":["*"],"ſecrets":["A"]}]}`,
		"variables": `{"steps":[{"variables":{},"VARIABLES":{"A":"1"}}]}`,
		"deploy":    `{"deploy":{},"Deploy":{"base":{"image":"x"}}}`,
	} {
		if _, err := postProcess([]byte(p), "proj-a"); err == nil || !strings.Contains(err.Error(), "duplicate") {
			t.Errorf("%s: err %v, want a duplicate key error", name, err)
		}
	}
}

// Only real image fields (layers and copy commands) are images; an "image"
// entry in variables, assets or caches is data.
func TestPostProcessImageNamesInDataIgnored(t *testing.T) {
	const bad = "ghcr.io/railwayapp/railpack-builder:mise-0.0.0"
	p := `{"caches":{"image":{"directory":"/c","type":"shared"}},
	  "steps":[{"name":"build","variables":{"image":"` + bad + `"},"assets":{"image":"` + bad + `"}}],
	  "deploy":{"variables":{"image":"` + bad + `"}}}`
	out, err := postProcess([]byte(p), "proj-a")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(out), bad) != 3 {
		t.Errorf("data entries changed:\n%s", out)
	}
}

func TestPlannerCtxErr(t *testing.T) {
	if plannerCtxErr(t.Context()) != nil {
		t.Error("live ctx gave an error")
	}
	own, cancel := context.WithTimeoutCause(t.Context(), 0, errPlannerTimeout)
	defer cancel()
	<-own.Done()
	if err := plannerCtxErr(own); err == nil || !strings.Contains(err.Error(), "timed out after 2m0s") {
		t.Errorf("planner deadline: %v", err)
	}
	parent, cancel2 := context.WithTimeout(t.Context(), 0)
	defer cancel2()
	child, cancel3 := context.WithTimeoutCause(parent, plannerTimeout, errPlannerTimeout)
	defer cancel3()
	<-child.Done()
	if err := plannerCtxErr(child); err == nil || strings.Contains(err.Error(), "2m0s") || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("parent deadline: %v", err)
	}
}

func TestPlanFromOutRefusesSymlinks(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "master.key")
	if err := os.WriteFile(secret, []byte(`{"logs":[{"Level":"error","Msg":"SECRETVALUE"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	for _, n := range []string{"plan.json", "info.json"} {
		if err := os.Symlink(secret, filepath.Join(out, n)); err != nil {
			t.Fatal(err)
		}
	}
	if p, err := planFromOut(out, 0); err == nil || p != nil {
		t.Errorf("symlinked plan.json read: %q %v", p, err)
	}
	_, err := planFromOut(out, 1)
	if !errors.Is(err, ErrNoBuildPlan) || strings.Contains(err.Error(), "SECRETVALUE") {
		t.Errorf("symlinked info.json: %v", err)
	}
	if _, err := planFromOut(out, 75); err == nil || !strings.Contains(err.Error(), "transient") {
		t.Errorf("exit 75: %v", err)
	}
	real := t.TempDir()
	if err := os.WriteFile(filepath.Join(real, "plan.json"), []byte(`{}`), 0o644); err != nil { //nolint:gosec // test file
		t.Fatal(err)
	}
	if p, err := planFromOut(real, 0); err != nil || string(p) != "{}" {
		t.Errorf("regular plan.json: %q %v", p, err)
	}
}

func TestShareRead(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	target := filepath.Join(outside, "target")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "f"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "x"), nil, 0o700); err != nil { //nolint:gosec // test file
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // G302: a dir needs x; the test checks shareRead adds o+rx.
		t.Fatal(err)
	}
	if err := shareRead(dir); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]os.FileMode{".": 0o705, "sub": 0o705, "sub/f": 0o604, "x": 0o704} {
		fi, err := os.Stat(filepath.Join(dir, p))
		if err != nil || fi.Mode().Perm() != want {
			t.Errorf("%s: mode %v %v, want %v", p, fi.Mode().Perm(), err, want)
		}
	}
	if fi, _ := os.Stat(target); fi.Mode().Perm() != 0o600 {
		t.Errorf("symlink target outside dir changed to %v", fi.Mode().Perm())
	}
}

func TestFreezeInstall(t *testing.T) {
	const env = `"YARN_ENABLE_IMMUTABLE_INSTALLS":"true"`
	npm, yarn := map[string]string{"package-lock.json": "{}"}, map[string]string{"yarn.lock": ""}
	for _, tc := range []struct {
		cmd       string
		files     map[string]string
		own       string // railpack.json
		ok, immut bool
	}{
		{"npm ci", npm, "", true, false},
		{"npm ci", yarn, "", false, false},
		// Railpack picks these by engines or mise.toml, next to npm's lockfile.
		{"yarn install --frozen-lockfile", npm, "", false, false},
		{"yarn install --check-cache", npm, "", false, false},
		{"bun install --frozen-lockfile", npm, "", false, false},
		{"pnpm install", npm, "", false, false},
		{"yarn install --frozen-lockfile", yarn, "", true, false},
		{"yarn install --check-cache", yarn, "", true, true},
		{"bun install --frozen-lockfile", map[string]string{"bun.lock": ""}, "", true, false},
		{"pnpm install --frozen-lockfile --prefer-offline", map[string]string{"pnpm-lock.yaml": ""}, "", true, false},
		{"pnpm install", npm, `{"cmd":"pnpm install"}`, true, false},
		{"yarn install --check-cache", npm, `"yarn install --check-cache"`, true, false},
	} {
		plan := []byte(`{"steps":[{"name":"install","commands":[{"path":"/x"},{"cmd":"` + tc.cmd + `"}]}]}`)
		out, err := freezeInstall(plan, writeTree(t, tc.files), tc.own)
		if (err == nil) != tc.ok || err != nil && !errors.Is(err, validate.ErrInvalid) || strings.Contains(string(out), env) != tc.immut {
			t.Errorf("%s with %v: %v %s", tc.cmd, tc.files, err, out)
		}
	}
}
