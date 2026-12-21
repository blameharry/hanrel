package build

import (
	"encoding/json"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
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

	out, err := postProcess(in, nil, "proj-a")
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
		_, err := postProcess(in, nil, "proj-a")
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
	out, err := postProcess(in, nil, "proj-a")
	if err != nil {
		t.Fatal(err)
	}
	if got := steps(t, decodePlan(t, out))[0]["inputs"].([]any)[0].(map[string]any)["image"]; got != "debian:12" {
		t.Errorf("image %v, want debian:12", got)
	}
}

func TestPostProcessSecrets(t *testing.T) {
	out, err := postProcess(nodePlan(t), []string{"B", "A"}, "proj-a")
	if err != nil {
		t.Fatal(err)
	}
	m := decodePlan(t, out)
	if got := m["secrets"]; !reflect.DeepEqual(got, []any{"A", "B"}) {
		t.Errorf("secrets %v, want [A B]", got)
	}
	installs := 0
	for _, s := range steps(t, m) {
		if strings.HasPrefix(s["name"].(string), "install") {
			installs++
			if got, ok := s["secrets"].([]any); !ok || len(got) != 0 {
				t.Errorf("step %v secrets %v, want []", s["name"], s["secrets"])
			}
		}
	}
	if installs == 0 {
		t.Fatal("fixture has no install step")
	}
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			if vars, ok := v["variables"].(map[string]any); ok {
				for _, k := range []string{"A", "B"} {
					if _, ok := vars[k]; ok {
						t.Errorf("variables contain user key %s: %v", k, vars)
					}
				}
			}
			for _, x := range v {
				walk(x)
			}
		case []any:
			for _, x := range v {
				walk(x)
			}
		}
	}
	walk(m)
}

// The frontend's cache-key only names cache mounts; BuildKit's layer key
// ignores mount ids. Every step must carry the project so two projects with
// identical inputs never share a layer.
func TestPostProcessCacheKeyInEveryStep(t *testing.T) {
	out, err := postProcess(nodePlan(t), nil, "proj-a")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range steps(t, decodePlan(t, out)) {
		vars, _ := s["variables"].(map[string]any)
		if vars["HANREL_CACHE_KEY"] != "proj-a" {
			t.Errorf("step %v variables %v, want HANREL_CACHE_KEY=proj-a", s["name"], vars)
		}
	}
	if _, err := postProcess(nodePlan(t), nil, "Bad Key"); err == nil {
		t.Error("invalid cache key accepted")
	}
}

func TestPostProcessExcludesGit(t *testing.T) {
	out, err := postProcess(nodePlan(t), nil, "proj-a")
	if err != nil {
		t.Fatal(err)
	}
	if ex, _ := decodePlan(t, out)["exclude"].([]any); !slices.Contains(ex, any(".git")) || !slices.Contains(ex, any("node_modules")) {
		t.Errorf("exclude %v, want node_modules and .git", ex)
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
		if _, err := postProcess([]byte(p), nil, "proj-a"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestRailpackCacheKeyPassed(t *testing.T) {
	r := Request{CacheKey: "proj-a", SecretsHash: "abc123"}
	extra, err := railpackArgs(r)
	if err != nil {
		t.Fatal(err)
	}
	args := buildxArgs("hanrel/x:1", "/gen/plan.json", "/src", nil, extra...)
	for _, want := range []string{"cache-key=proj-a", "BUILDKIT_SYNTAX=" + railpackFrontend, "secrets-hash=abc123"} {
		if i := slices.Index(args, want); i < 1 || args[i-1] != "--build-arg" {
			t.Errorf("args %v lack --build-arg %s", args, want)
		}
	}
	for _, a := range args {
		if strings.Contains(a, "github-token") {
			t.Errorf("args pass a github token: %v", args)
		}
	}
	if _, err := railpackArgs(Request{CacheKey: "proj-a", SecretsHash: "x y"}); err == nil {
		t.Error("non-hex secrets hash accepted")
	}
}

func TestPlannerSpec(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "leak")
	s := plannerSpec("/s", "/o")
	if !reflect.DeepEqual(s.Env, []string{"HOME=/root"}) {
		t.Errorf("Env %v", s.Env)
	}
	if !reflect.DeepEqual(s.Binds, []string{"/s:/src:ro", "/o:/out:rw"}) {
		t.Errorf("Binds %v", s.Binds)
	}
	if !reflect.DeepEqual(s.Cmd, []string{"prepare", "/src", "--plan-out", "/out/plan.json", "--info-out", "/out/info.json"}) {
		t.Errorf("Cmd %v", s.Cmd)
	}
	if s.Image != plannerTag() {
		t.Errorf("Image %q, want %q", s.Image, plannerTag())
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
