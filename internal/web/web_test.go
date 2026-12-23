package web

import (
	"net/http/httptest"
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
