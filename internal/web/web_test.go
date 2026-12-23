package web

import (
	"io/fs"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
)

func TestHandler(t *testing.T) {
	js := strings.Repeat("console.log(1);", 100)
	h := handler(fstest.MapFS{
		"index.html":       {Data: []byte("<!doctype html>app")},
		"assets/app-1a.js": {Data: []byte(js)},
		".gitkeep":         {},
	})
	get := func(method, path, enc string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		r.Header.Set("Accept-Encoding", enc)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	for _, p := range []string{"/", "/projects/web", "/../../etc/passwd", "/.gitkeep"} {
		w := get("GET", p, "")
		if w.Code != 200 || w.Body.String() != "<!doctype html>app" || w.Header().Get("Cache-Control") != "no-cache" || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") {
			t.Errorf("%s: %d %v %s", p, w.Code, w.Header(), w.Body)
		}
		csp := w.Header().Get("Content-Security-Policy")
		if !strings.Contains(csp, "default-src 'none'") || strings.Contains(csp, "unsafe") || !strings.Contains(csp, "frame-ancestors 'none'") || w.Header().Get("X-Frame-Options") != "DENY" {
			t.Errorf("%s headers: %v", p, w.Header())
		}
	}
	if w := get("GET", "/assets/app-1a.js", "gzip, br"); w.Code != 200 || w.Header().Get("Content-Encoding") != "gzip" || w.Body.Len() >= len(js) || !strings.Contains(w.Header().Get("Cache-Control"), "immutable") {
		t.Errorf("gzip: %d %v", w.Code, w.Header())
	}
	if w := get("GET", "/assets/app-1a.js", ""); w.Body.String() != js || w.Header().Get("Content-Encoding") != "" {
		t.Errorf("plain: %v", w.Header())
	}
	if w := get("GET", "/assets/gone.js", ""); w.Code != 404 { // never index.html as a script
		t.Errorf("missing asset: %d", w.Code)
	}
	if w := get("POST", "/", ""); w.Code != 405 {
		t.Errorf("POST: %d", w.Code)
	}
}

func TestWithoutBuild(t *testing.T) {
	w := httptest.NewRecorder()
	handler(fstest.MapFS{".gitkeep": {}}).ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	if w.Code != 404 || !strings.Contains(w.Body.String(), "without the dashboard") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

// The real build must load under the policy: no inline script or style, and
// every script and style a file the binary has. CI sets HANREL_WEB_BUILT after
// building; elsewhere it runs when there is a build.
func TestBuiltDashboardFitsPolicy(t *testing.T) {
	sub, err := fs.Sub(dist, "dist")
	if err != nil {
		t.Fatal(err)
	}
	b, err := fs.ReadFile(sub, "index.html")
	if err != nil {
		if os.Getenv("HANREL_WEB_BUILT") != "" {
			t.Fatal(err)
		}
		t.Skip("the dashboard is not built")
	}
	html := string(b)
	if m := regexp.MustCompile(`(?i)<script>|<script[^>]*>[^<]|<style|\sstyle=|\son[a-z]+=|javascript:`).FindString(html); m != "" {
		t.Errorf("inline code in index.html: %q", m)
	}
	refs := regexp.MustCompile(`(?:src|href)="([^"]+)"`).FindAllStringSubmatch(html, -1)
	if len(refs) < 3 {
		t.Fatalf("references: %v", refs)
	}
	for _, r := range refs {
		if _, err := fs.Stat(sub, strings.TrimPrefix(r[1], "/")); err != nil {
			t.Errorf("%s: %v", r[1], err)
		}
	}
}
