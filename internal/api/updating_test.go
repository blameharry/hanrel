package api

import (
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// While an update can still go back, no route changes anything, whoever asks:
// every registered one is tried. Reading goes on.
func TestUpdatingRefusesChanges(t *testing.T) {
	f := setup(t)
	b := f.setupOwner(t)
	f.s.SetUpdating(true)
	wildcard := regexp.MustCompile(`\{[^}]+\}`)
	changes := 0
	for _, p := range append(slices.Concat(f.s.mux.patterns, f.s.authMux.patterns), "POST "+webhookPath) {
		method, path, ok := strings.Cut(p, " ")
		if !ok {
			continue
		}
		path = wildcard.ReplaceAllString(strings.ReplaceAll(path, "{name}", "alpha"), "1")
		for who, w := range map[string]*httptest.ResponseRecorder{"token": f.req(t, method, path, f.tokA, "{}"), "nobody": f.req(t, method, path, "", "{}")} {
			if refused := w.Code == 503 && strings.Contains(w.Body.String(), `"updating"`); refused != (method != "GET") {
				t.Errorf("%s %s by %s: %d", method, path, who, w.Code)
			}
		}
		if method != "GET" {
			changes++
		}
	}
	if changes < 40 {
		t.Fatalf("only %d routes that change something", changes)
	}
	w := b.do(t, "POST", "/api/auth/login", `{"email":"x@example.test","password":"x"}`)
	if w.Code != 503 || w.Header().Get("Retry-After") == "" || !strings.Contains(w.Body.String(), `"code":"updating"`) || !strings.Contains(w.Body.String(), "an update of hanrel is finishing") {
		t.Errorf("sign in: %d %v %s", w.Code, w.Header(), w.Body)
	}
	if w := f.req(t, "GET", "/api/overview", f.tokA, ""); w.Code != 200 {
		t.Errorf("the overview: %d %s", w.Code, w.Body)
	}
	f.s.SetUpdating(false)
	if w := f.req(t, "POST", "/api/projects/alpha/services", f.tokA, `{"name":"later","type":"worker"}`); w.Code != 201 {
		t.Errorf("once it is ready: %d %s", w.Code, w.Body)
	}
}
