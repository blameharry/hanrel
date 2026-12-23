// Package web serves the dashboard: the built single page app, embedded in
// the binary. Build it with `npm ci && npm run build` in web/ before
// `go build`; without that the binary works but says the dashboard is missing.
package web

import (
	"bytes"
	"compress/gzip"
	"embed"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
)

//go:embed all:dist
var dist embed.FS

// policy lets the page load only its own files and call only its own API.
// There is no inline script or style, and none is allowed. form-action
// includes GitHub because its App manifest flow starts with a form post.
const policy = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; font-src 'self'; connect-src 'self'; manifest-src 'self'; " +
	"base-uri 'none'; form-action 'self' https://github.com; frame-ancestors 'none'"

type file struct {
	body, gz []byte
	mime     string
}

// Handler serves the embedded dashboard.
func Handler() http.Handler {
	sub, err := fs.Sub(dist, "dist")
	if err != nil {
		panic(err) // the directory is embedded above
	}
	return handler(sub)
}

func handler(fsys fs.FS) http.Handler {
	files := map[string]file{}
	_ = fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error { // an embedded FS does not fail to read
		if err != nil || d.IsDir() || strings.HasPrefix(path.Base(p), ".") {
			return err
		}
		b, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		f := file{body: b, mime: mime.TypeByExtension(path.Ext(p))}
		if f.mime == "" {
			f.mime = "application/octet-stream"
		}
		var z bytes.Buffer
		w, _ := gzip.NewWriterLevel(&z, gzip.BestCompression) // the level is valid
		_, _ = w.Write(b)                                      // a buffer does not fail
		_ = w.Close()
		if z.Len() < len(b)*9/10 {
			f.gz = z.Bytes()
		}
		files["/"+p] = f
		return nil
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", policy)
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Permissions-Policy", "camera=(), geolocation=(), microphone=()")
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		p := path.Clean("/" + r.URL.Path)
		f, ok := files[p]
		switch {
		case ok && strings.HasPrefix(p, "/assets/"): // named by content hash
			h.Set("Cache-Control", "public, max-age=31536000, immutable")
		case ok:
			h.Set("Cache-Control", "no-cache")
		case strings.HasPrefix(p, "/assets/"):
			http.NotFound(w, r)
			return
		default: // a page of the app: its router takes it from here
			h.Set("Cache-Control", "no-cache")
			if f, ok = files["/index.html"]; !ok {
				http.Error(w, "This hanrel binary was built without the dashboard. The API and the CLI work as usual.", http.StatusNotFound)
				return
			}
		}
		body := f.body
		h.Set("Content-Type", f.mime)
		if f.gz != nil {
			h.Set("Vary", "Accept-Encoding")
			if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
				h.Set("Content-Encoding", "gzip")
				body = f.gz
			}
		}
		h.Set("Content-Length", strconv.Itoa(len(body)))
		if r.Method == http.MethodGet {
			_, _ = w.Write(body) // client went away; nothing to do
		}
	})
}
