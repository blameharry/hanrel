//go:build integration && languages

package e2e

import (
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/store"
)

// languages are what the README and the design promise to build and run without
// any configuration, each with a tiny app in testdata/lang that answers
// "hello <name>", a text its source does not hold in a form that could be served
// as it is (but for static, where there is nothing to run). Next.js has tests of its own (nextjs_test.go).
var languages = []string{
	"node", "python", "go", "ruby", "php", "rust", "java",
	"vite", "astro", "remix", "sveltekit", "nuxt", "static",
	failing,
}

// failing prints a reason and exits, which must reach the user through whatever
// Railpack starts an app with (TestStartFailures has Dockerfile apps only).
const failing = "failing"

// TestLanguages deploys an app of every promised language and framework and
// asks for its page. Building one is not enough: it has to start as hanrel runs
// it, without a capability and without a way to gain one. HANREL_LANGUAGES
// (names and spaces) picks some.
func TestLanguages(t *testing.T) {
	picked := strings.Fields(os.Getenv("HANREL_LANGUAGES"))
	for _, name := range picked {
		if !slices.Contains(languages, name) {
			t.Fatalf("no app called %q; there are %v", name, languages)
		}
	}
	dir := t.TempDir()
	h, stopServe := startServe(t, dir)
	own, made := project, map[string]string{} // project name to ID
	t.Cleanup(func() {                        // all at the end, once serve has stopped: they share a builder
		_ = stopServe()
		for name, id := range made {
			project = name // whose images and network cleanup looks for
			cleanup(t, dir, id)
		}
		project = own
	})
	for _, name := range languages { // never a name from the environment: gosec takes it for SSRF, on some runs only
		if len(picked) > 0 && !slices.Contains(picked, name) {
			continue
		}
		t.Run(name, func(t *testing.T) {
			app := name + own
			var p store.Project
			h.call(t, "POST", "/api/projects", map[string]any{"name": app, "repoUrl": repo(t, "lang/"+name)}, &p)
			made[app] = p.ID
			start := time.Now()
			var dep store.Deploy
			h.call(t, "POST", "/api/projects/"+app+"/deploys", map[string]any{}, &dep)
			for deadline := start.Add(15 * time.Minute); dep.Status != "live" && dep.Status != "failed" && time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
				h.call(t, "GET", "/api/deploys/"+dep.ID, nil, &dep)
			}
			want := "live"
			if name == failing {
				want = "failed"
			}
			if dep.Status != want {
				t.Fatalf("%s: %s\nbuild log:\n%s\nits own log:\n%s", dep.Status, dep.Error, last(h.text(t, "/api/deploys/"+dep.ID+"/logs?type=build")), last(h.text(t, "/api/deploys/"+dep.ID+"/logs")))
			}
			if name == failing {
				log := h.text(t, "/api/deploys/"+dep.ID+"/logs")
				if !strings.HasPrefix(dep.Error, "the app exited with code 1 after ") {
					t.Errorf("error = %q", dep.Error)
				}
				for _, s := range []string{"reading the settings", "DATABASE_URL is not set", "hanrel: " + dep.Error} {
					if !strings.Contains(log, s) {
						t.Errorf("no %q in its own log:\n%s", s, log)
					}
				}
				return
			}
			code, body := h.getHost(t, app+".localtest")
			if code != http.StatusOK || !strings.Contains(body, "hello "+name) {
				t.Fatalf("%d %.300q", code, body)
			}
			t.Logf("deployed and answering in %v", time.Since(start).Round(time.Second))
		})
	}
}

// last is the end of a log, where the reason is.
func last(log string) string { return log[max(0, len(log)-3000):] }
