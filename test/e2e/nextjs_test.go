//go:build integration && nextjs

package e2e

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/data"
	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/store"
)

// The Next.js matrix: the apps in testdata/next-matrix deployed by hanrel and
// checked by what they answer, through its proxy. HANREL_NEXT picks the
// release (14, 15 or 16); CI runs one job for each.
func nextVersion(t *testing.T) string {
	t.Helper()
	v := os.Getenv("HANREL_NEXT")
	if v == "" {
		t.Fatal("set HANREL_NEXT to 14, 15 or 16")
	}
	return v
}

// nextApp is a deployed fixture. Containers replaced by a deploy stay up, so a
// test can still ask the old one.
type nextApp struct {
	h       harness
	d       *deploy.Deployer
	src     string
	project store.Project
}

// newNextApp makes a repo of the fixture dirs laid over each other, and a
// project of it.
func newNextApp(t *testing.T, dirs ...string) *nextApp {
	t.Helper()
	a := &nextApp{src: t.TempDir()}
	for _, d := range dirs {
		root := filepath.Join("testdata", "next-matrix", d)
		err := filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			if e.IsDir() {
				return os.MkdirAll(filepath.Join(a.src, rel), 0o750)
			}
			b, err := os.ReadFile(p) //nolint:gosec // G304: the test's own testdata
			if err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(a.src, rel), b, 0o600) //nolint:gosec // G703: the test's own temp repo
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	git(t, a.src, "init", "-q", "-b", "main")
	a.commit(t)
	dir := t.TempDir()
	h, stop := startServe(t, dir, func(d *deploy.Deployer) {
		a.d = d
		d.DrainDelay = time.Hour // serve's stop still ends the wait
	})
	a.h = h
	h.call(t, "POST", "/api/projects", map[string]any{"name": project, "repoUrl": a.src, "port": 3000}, &a.project)
	t.Cleanup(func() { cleanupNext(t, dir, a.project.ID) })
	t.Cleanup(func() { _ = stop() })
	return a
}

func (a *nextApp) commit(t *testing.T) string {
	t.Helper()
	git(t, a.src, "add", ".")
	git(t, a.src, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "x")
	out, err := exec.Command("git", "-C", a.src, "rev-parse", "HEAD").Output() //nolint:gosec // G204: fixed binary, test temp dir
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

// release changes "release=<from>" to "release=<to>" in the app and commits it.
func (a *nextApp) release(t *testing.T, from, to string) string {
	t.Helper()
	for _, dir := range []string{"app", "components"} {
		err := filepath.WalkDir(filepath.Join(a.src, dir), func(p string, e fs.DirEntry, err error) error {
			if os.IsNotExist(err) {
				return nil
			}
			if err != nil || e.IsDir() {
				return err
			}
			b, err := os.ReadFile(p) //nolint:gosec // G304: the test's own temp repo
			if err != nil {
				return err
			}
			return os.WriteFile(p, bytes.ReplaceAll(b, []byte("release="+from), []byte("release="+to)), 0o600) //nolint:gosec // G122: the test's own temp repo
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return a.commit(t)
}

func (a *nextApp) deploy(t *testing.T) store.Deploy {
	t.Helper()
	return a.h.deploy(t, "/api/projects/"+project+"/deploys", map[string]string{})
}

// preview deploys branch at sha and returns it as a site.
func (a *nextApp) preview(t *testing.T, branch, sha string) site {
	t.Helper()
	deps, err := a.d.PreparePreview(context.Background(), a.project.ID, deploy.PreviewDeploy{Preview: store.Preview{Branch: branch}, SHA: sha})
	if err != nil {
		t.Fatal(err)
	}
	if dep, err := a.d.Execute(context.Background(), deps[0]); err != nil {
		t.Fatalf("preview deploy: %v\nbuild log:\n%s", err, a.h.text(t, "/api/deploys/"+dep.ID+"/logs?type=build"))
	}
	label, err := deploy.PreviewLabel(project, branch)
	if err != nil {
		t.Fatal(err)
	}
	return site{base: a.h.proxy, host: deploy.PreviewHost(label, "localtest")}
}

// live is the app as visitors reach it.
func (a *nextApp) live() site { return site{base: a.h.proxy, host: host} }

// container is one deploy's container, asked directly.
func (a *nextApp) container(t *testing.T, dep store.Deploy) site {
	t.Helper()
	dep, err := a.d.Store.GetDeploy(dep.ID)
	if err != nil || dep.Addr == "" {
		t.Fatalf("no address for deploy %s: %v", dep.ID, err)
	}
	return site{base: "http://" + dep.Addr, host: host}
}

type site struct{ base, host string }

type answer struct {
	status int
	header http.Header
	body   string
}

func (s site) do(t *testing.T, method, path string, body io.Reader, headers ...string) answer {
	t.Helper()
	req, err := http.NewRequest(method, s.base+path, body) //nolint:gosec // G704: the test's own server
	if err != nil {
		t.Fatal(err)
	}
	req.Host = s.host
	for h := range slices.Chunk(headers, 2) {
		req.Header.Set(h[0], h[1])
	}
	resp, err := http.DefaultTransport.RoundTrip(req) //nolint:gosec // G704: the test's own server; follows no redirect
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return answer{resp.StatusCode, resp.Header, strings.ReplaceAll(string(b), "<!-- -->", "")}
}

func (s site) get(t *testing.T, path string, headers ...string) answer {
	t.Helper()
	a := s.do(t, "GET", path, nil, headers...)
	if a.status != 200 {
		t.Fatalf("GET %s%s = %d %s", s.host, path, a.status, a.body)
	}
	return a
}

func (s site) post(t *testing.T, path string) {
	t.Helper()
	if a := s.do(t, "POST", path, nil); a.status != 200 {
		t.Fatalf("POST %s = %d %s", path, a.status, a.body)
	}
}

// val is what path shows as key=<value>;
func (s site) val(t *testing.T, path, key string, headers ...string) string {
	t.Helper()
	body := s.get(t, path, headers...).body
	m := regexp.MustCompile(regexp.QuoteMeta(key) + `=([^;<]+);`).FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("%s shows no %s: %s", path, key, body)
	}
	return m[1]
}

func same(t *testing.T, what, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s: got %s, want the same as before, %s", what, got, want)
	}
}

func differs(t *testing.T, what, got, old string) {
	t.Helper()
	if got == old {
		t.Errorf("%s: still %s", what, old)
	}
}

var (
	chunkRe = regexp.MustCompile(`/_next/static/[^"'\\ ?]+\.js`)
	inputRe = regexp.MustCompile(`<input[^>]*>`)
	attrRe  = regexp.MustCompile(`(name|value)="([^"]*)"`)
)

func cookies(a answer) string {
	var out []string
	for _, c := range (&http.Response{Header: a.header}).Cookies() {
		out = append(out, c.Name+"="+c.Value)
	}
	return strings.Join(out, "; ")
}

func TestNextMatrix(t *testing.T) {
	app := newNextApp(t, "common", "next"+nextVersion(t))
	app.h.setEnv(t, "HANREL_NEXT_CACHE_MB", "8") // so that a flood can fill it
	one := app.deploy(t)
	s := app.live()

	t.Run("caches", func(t *testing.T) {
		same(t, "static page", s.val(t, "/path", "path"), s.val(t, "/path", "path"))
		same(t, "fetch", s.val(t, "/data", "fetch"), s.val(t, "/data", "fetch"))
		same(t, "unstable_cache", s.val(t, "/data", "fn"), s.val(t, "/data", "fn"))
		same(t, "getStaticProps on demand", s.val(t, "/legacy/later", "legacy later"), s.val(t, "/legacy/later", "legacy later"))
	})
	t.Run("ISR", func(t *testing.T) {
		old := s.val(t, "/isr", "isr")
		for end := time.Now().Add(20 * time.Second); s.val(t, "/isr", "isr") == old; time.Sleep(500 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("the page never renewed")
			}
		}
	})
	t.Run("proxy, SSR and edge", func(t *testing.T) {
		if h := s.get(t, "/ssr?q=a").header.Get("X-From-Proxy"); h != "1" {
			t.Errorf("X-From-Proxy = %q", h)
		}
		same(t, "SSR", s.val(t, "/ssr?q=a", "ssr"), "a")
		same(t, "rewrite", s.val(t, "/rewritten", "ssr"), "rewritten")
		same(t, "edge route", s.get(t, "/api/edge").body, "edge")
	})
	t.Run("streaming", func(t *testing.T) {
		req, _ := http.NewRequest("GET", s.base+"/stream", nil)
		req.Host = s.host
		start := time.Now()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var got bytes.Buffer
		at := map[string]time.Duration{}
		buf := make([]byte, 4096)
		for err == nil {
			var n int
			n, err = resp.Body.Read(buf)
			got.Write(buf[:n])
			for _, part := range []string{"fast part", "slow part"} {
				if _, seen := at[part]; !seen && strings.Contains(got.String(), part) {
					at[part] = time.Since(start)
				}
			}
		}
		if len(at) != 2 || at["slow part"]-at["fast part"] < time.Second {
			t.Errorf("parts arrived at %v, want the fast one well before the slow one", at)
		}
	})
	t.Run("draft mode", func(t *testing.T) {
		c := cookies(s.get(t, "/api/draft"))
		same(t, "with the cookie", s.val(t, "/draft", "draft", "Cookie", c), "true")
		same(t, "without it", s.val(t, "/draft", "draft"), "false")
	})

	t.Run("images", func(t *testing.T) { nextImages(t, s) })
	t.Run("a visitor cannot empty, flood or poison the cache", func(t *testing.T) { hostileVisitor(t, app, one) })

	// What an open tab holds when the next deploy lands.
	form := s.get(t, "/action").body
	home := s.get(t, "/").body
	page, fetched, fn := s.val(t, "/path", "path"), s.val(t, "/data", "fetch"), s.val(t, "/data", "fn")
	chunks := staticFiles(t, one)

	app.release(t, "one", "two")
	two := app.deploy(t)
	old, cur := app.container(t, one), app.container(t, two)

	t.Run("redeploy", func(t *testing.T) {
		if !strings.Contains(s.get(t, "/").body, "release=two") {
			t.Error("the new release is not served")
		}
		same(t, "fetch data", s.val(t, "/data", "fetch"), fetched)
		same(t, "unstable_cache data", s.val(t, "/data", "fn"), fn)
		differs(t, "a page belongs to its build", s.val(t, "/path", "path"), page)
	})
	t.Run("old tab, new deploy", func(t *testing.T) {
		if len(chunkRe.FindAllString(home, -1)) == 0 || len(chunks) == 0 {
			t.Fatal("no chunks to ask for")
		}
		for _, c := range append(chunkRe.FindAllString(home, -1), chunks...) {
			if a := s.do(t, "GET", c, nil); a.status != 200 || !strings.Contains(a.header.Get("Cache-Control"), "immutable") {
				t.Errorf("%s = %d, Cache-Control %q", c, a.status, a.header.Get("Cache-Control"))
			}
		}
		var body bytes.Buffer
		w := multipart.NewWriter(&body)
		for _, in := range inputRe.FindAllString(form, -1) {
			attr := map[string]string{}
			for _, m := range attrRe.FindAllStringSubmatch(in, -1) {
				attr[m[1]] = strings.NewReplacer("&quot;", `"`, "&amp;", "&", "&#x27;", "'").Replace(m[2])
			}
			if attr["name"] == "word" {
				attr["value"] = "old"
			}
			_ = w.WriteField(attr["name"], attr["value"])
		}
		_ = w.Close()
		a := s.do(t, "POST", "/action", &body, "Content-Type", w.FormDataContentType(), "Origin", "http://"+host)
		if a.status != http.StatusSeeOther || !strings.Contains(cookies(a), "said=closure-old") {
			t.Errorf("a form of the old build: %d, cookies %q", a.status, cookies(a))
		}
	})
	t.Run("invalidation on the old container reaches the new one", func(t *testing.T) {
		page := cur.val(t, "/path", "path")
		old.post(t, "/api/revalidate?tag=data")
		old.post(t, "/api/revalidate?path=/path")
		next := s.val(t, "/data", "fetch")
		differs(t, "fetch after revalidateTag", next, fetched)
		differs(t, "unstable_cache after revalidateTag", s.val(t, "/data", "fn"), fn)
		same(t, "both containers then share", old.val(t, "/data", "fetch"), next)
		differs(t, "page after revalidatePath", s.val(t, "/path", "path"), page)

		legacy := s.val(t, "/legacy/built", "legacy built")
		old.get(t, "/api/legacy-revalidate?path=/legacy/built")
		after := s.val(t, "/legacy/built", "legacy built")
		differs(t, "page after res.revalidate", after, legacy)
		same(t, "and it is kept", s.val(t, "/legacy/built", "legacy built"), after)
	})
	t.Run("previews share nothing", func(t *testing.T) {
		data := s.val(t, "/data", "fn")
		git(t, app.src, "checkout", "-q", "-b", "feat")
		sha := app.release(t, "two", "feat")
		a := app.preview(t, "feat", sha)
		git(t, app.src, "checkout", "-q", "-b", "other")
		b := app.preview(t, "other", sha)
		av, bv := a.val(t, "/data", "fn"), b.val(t, "/data", "fn")
		differs(t, "preview against production", av, data)
		differs(t, "preview against preview", bv, av)
		a.post(t, "/api/revalidate?tag=data")
		differs(t, "its own tag", a.val(t, "/data", "fn"), av)
		same(t, "production after a preview's revalidateTag", s.val(t, "/data", "fn"), data)
		same(t, "the other preview after it", b.val(t, "/data", "fn"), bv)
		git(t, app.src, "checkout", "-q", "main")
	})
	t.Run("rollback", func(t *testing.T) {
		page, data := old.val(t, "/path", "path"), s.val(t, "/data", "fn")
		app.h.deploy(t, "/api/deploys/"+one.ID+"/rollback", nil)
		if !strings.Contains(s.get(t, "/").body, "release=one") {
			t.Error("the old release is not served")
		}
		same(t, "the old build's page", s.val(t, "/path", "path"), page)
		same(t, "data", s.val(t, "/data", "fn"), data)
	})
}

// nextImages checks next/image: local and remote pictures, remotePatterns, and
// that the optimizer cannot be used to reach a private address.
func nextImages(t *testing.T, s site) {
	img := func(src string) answer {
		return s.do(t, "GET", "/_next/image?w=64&q=75&url="+url.QueryEscape(src), nil, "Accept", "image/webp")
	}
	if a := img("/pic.png"); a.status != 200 || a.header.Get("Content-Type") != "image/webp" || len(a.body) > 20_000 {
		t.Errorf("local picture: %d %s, %d bytes", a.status, a.header.Get("Content-Type"), len(a.body))
	}
	if a := img("https://raw.githubusercontent.com/nodejs/node/v24.0.0/test/fixtures/person.jpg"); a.status != 200 || a.header.Get("Content-Type") != "image/webp" {
		t.Errorf("remote picture: %d %s %.200s", a.status, a.header.Get("Content-Type"), a.body)
	}
	if a := img("https://raw.githubusercontent.com/other/x.png"); a.status != 400 {
		t.Errorf("a path remotePatterns does not allow: %d, want 400", a.status)
	}
	// remotePatterns refuses this address, but not a redirect to it. Next 14 and
	// 15 follow one and have no option against it, which the README says; on 16
	// hanrel turns redirects off when the app allows private addresses.
	inside := "http://127.0.0.1:3000/pic.png"
	if a := img(inside); a.status != 400 {
		t.Errorf("a refused address: %d, want 400", a.status)
	}
	hop := img("http://127.0.0.1:3000/api/hop?to=" + url.QueryEscape(inside))
	if followed := hop.status == 200; followed != (nextVersion(t) != "16") {
		t.Errorf("a redirect to a refused address on Next %s: %d %.200s", nextVersion(t), hop.status, hop.body)
	}
	private := os.Getenv("EGRESS_NONHOST_IP")
	if private == "" {
		if os.Getenv("GITHUB_ACTIONS") == "true" {
			t.Fatal("EGRESS_NONHOST_IP is not set")
		}
		return // no egress policy on a dev machine
	}
	target := "http://" + private + ":18080/pic.png"
	resp, err := http.Get(target) //nolint:gosec // G107: the CI fixture's own address
	if err != nil {
		t.Fatalf("positive control: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("positive control: %s", resp.Status)
	}
	if a := img(target); a.status < 400 {
		t.Errorf("the optimizer reached a private address: %d %s", a.status, a.header.Get("Content-Type"))
	}
}

// cacheState counts the entries in dep's cache volume and the bytes of its
// invalidation log.
func cacheState(t *testing.T, a *nextApp, dep store.Deploy) (entries int, log string) {
	t.Helper()
	d, err := a.d.Store.GetDeploy(dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	return len(strings.Fields(dockerOut(t, "exec", d.ContainerID, "find", "/hanrel-cache/entries", "-type", "f"))),
		dockerOut(t, "exec", d.ContainerID, "find", "/hanrel-cache/tags", "-type", "f", "-size", "+0", "-printf", "%f %s ")
}

// hostileVisitor sends what a visitor can choose, and checks that others still
// get what was cached, and that the cache did not grow or lose anything by it.
func hostileVisitor(t *testing.T, app *nextApp, dep store.Deploy) {
	s := app.live()
	useful := func() map[string]string {
		return map[string]string{
			"fetch": s.val(t, "/data", "fetch"), "unstable_cache": s.val(t, "/data", "fn"),
			"static page": s.val(t, "/path", "path"), "page made on demand": s.val(t, "/legacy/kept", "legacy kept"),
		}
	}
	want := useful()
	check := func(after string) {
		t.Helper()
		for k, v := range useful() {
			same(t, k+" after "+after, v, want[k])
		}
	}
	time.Sleep(61 * time.Second) // asked for again after probation: these are in use
	check("a minute")
	entries, log := cacheState(t, app, dep)

	// Variants of pages that are cached: no new entry, nothing invalidated, and
	// the next visitor gets the page, not the variant.
	for _, h := range [][]string{
		{"x-prerender-revalidate", "x"},
		{"x-prerender-revalidate", "x", "x-prerender-revalidate-if-generated", "1"},
		{"x-next-revalidated-tags", "data", "x-next-revalidate-tag-token", "x"},
		{"RSC", "1"},
		{"RSC", "1", "Next-Router-Prefetch", "1"},
		{"RSC", "1", "Next-Router-Prefetch", "1", "Next-Router-Segment-Prefetch", "/_tree"},
		{"RSC", "1", "Next-Router-State-Tree", "%5B%22%22%5D", "Next-Url", "/other"},
		{"x-nextjs-data", "1"},
		{"x-matched-path", "/isr", "x-now-route-matches", "1=other", "x-invoke-path", "/isr"},
		{"x-middleware-rewrite", "/isr", "x-middleware-prefetch", "1", "x-middleware-subrequest", "middleware"},
		{"Cookie", "__prerender_bypass=x; __next_preview_data=x"},
		{"Cache-Control", "no-cache", "Pragma", "no-cache"},
		{"X-Forwarded-Host", "evil.example", "Accept", "text/x-component"},
	} {
		for _, path := range []string{"/path", "/legacy/kept", "/legacy/built"} {
			s.do(t, "GET", path, nil, h...)
			s.do(t, "GET", path+"?a=1&_rsc=x&nxtPid=other&__nextLocale=xx&amp=1", nil, h...)
			s.do(t, "HEAD", path, nil, h...)
		}
		for _, path := range []string{"/path", "/legacy/kept"} {
			if a := s.get(t, path); !strings.HasPrefix(a.header.Get("Content-Type"), "text/html") || !strings.Contains(a.body, "<main>") || strings.Contains(a.body, "evil.example") {
				t.Errorf("%s after a request with %v: %s %.200s", path, h, a.header.Get("Content-Type"), a.body)
			}
		}
		check(strings.Join(h, " "))
	}
	for i := range 50 {
		s.get(t, fmt.Sprintf("/path?q=%d", i))
		s.get(t, fmt.Sprintf("/legacy/kept?q=%d", i))
	}
	s.do(t, "POST", "/path", strings.NewReader("[]"), "Next-Action", strings.Repeat("a", 40), "Origin", "http://"+host)
	check("queries and a made up action")
	// Next 14 keeps a second copy of a page for ?amp=1, one and no more. The rest
	// adds at most the built page, which may have been stored by now.
	more := 1
	if nextVersion(t) == "14" {
		more = 3
	}
	if n, l := cacheState(t, app, dep); n > entries+more || l != log {
		t.Errorf("variants left %d entries and the log %q, before %d and %q", n, l, entries, log)
	}

	flood := func(n int, path func(int) string, h ...string) {
		t.Helper()
		var wg sync.WaitGroup
		var failed atomic.Int32
		for w := range 16 {
			wg.Go(func() {
				for i := w; i < n; i += 16 {
					req, _ := http.NewRequest("GET", s.base+path(i), nil)
					req.Host = s.host
					for j := 0; j+1 < len(h); j += 2 {
						req.Header.Set(h[j], h[j+1])
					}
					resp, err := http.DefaultClient.Do(req)
					if err != nil {
						failed.Add(1)
						continue
					}
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
					if resp.StatusCode != 200 {
						failed.Add(1)
					}
				}
			})
		}
		wg.Wait()
		if f := failed.Load(); f > int32(n/10) { //nolint:gosec // G115: n is a small constant
			t.Fatalf("%d of %d flood requests failed, so it proves nothing", f, n)
		}
	}
	long := strings.Repeat("x", 6000)
	flood(1500, func(i int) string { return fmt.Sprintf("/legacy/%d%s", i, long) }, "x-prerender-revalidate", "x")
	check("1500 new pages that claim to be revalidations")
	if _, l := cacheState(t, app, dep); l != log {
		t.Errorf("the flood wrote to the invalidation log: %q, before %q", l, log)
	}
	flood(3000, func(i int) string { return fmt.Sprintf("/legacy/flood-%d", i) })
	check("3000 more new pages")
	time.Sleep(2 * time.Second) // the last trim
	if n, _ := cacheState(t, app, dep); n > 8<<20/4096 {
		t.Errorf("%d entries, over the bound", n)
	}
}

// staticFiles lists the browser scripts in the image of dep.
func staticFiles(t *testing.T, dep store.Deploy) []string {
	t.Helper()
	out := dockerOut(t, "run", "--rm", "--network", "none", "--entrypoint", "find", dep.Image, ".next/static", "-name", "*.js")
	var files []string
	for _, f := range strings.Fields(out) {
		files = append(files, (&url.URL{Path: "/_next/" + strings.TrimPrefix(f, ".next/")}).EscapedPath())
	}
	return files
}

// An app in a pnpm workspace, which uses another package of it.
func TestNextWorkspace(t *testing.T) {
	if nextVersion(t) != "16" {
		t.Skip("Next 16 only")
	}
	app := newNextApp(t, "workspace")
	app.h.call(t, "PATCH", "/api/projects/"+project+"/services/web", map[string]any{"rootDir": "apps/web"}, nil)
	app.deploy(t)
	s := app.live()
	if b := s.get(t, "/").body; !strings.Contains(b, "release=one") || !strings.Contains(b, "shared=workspace;") {
		t.Errorf("page: %s", b)
	}
	same(t, "public file", strings.TrimSpace(s.get(t, "/file.txt").body), "public file")
	for _, c := range chunkRe.FindAllString(s.get(t, "/").body, -1) {
		s.get(t, c)
	}
	old := s.val(t, "/isr", "isr")
	for end := time.Now().Add(20 * time.Second); s.val(t, "/isr", "isr") == old; time.Sleep(500 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the page never renewed")
		}
	}
}

// The cache in a Redis the service asks for: used once an entry passed probation, never
// needed, and never shared with a preview.
func TestNextRedis(t *testing.T) {
	if nextVersion(t) != "16" {
		t.Skip("Next 16 only; the store does not depend on the release")
	}
	app := newNextApp(t, "common", "next16")
	base := "/api/projects/" + project + "/databases"
	app.h.call(t, "POST", base, map[string]any{"name": "cache", "engine": store.Redis, "services": []string{"web"}, "config": map[string]any{"memoryMB": 256}}, nil)
	db := app.h.available(t, base+"/cache")
	app.h.call(t, "PATCH", "/api/projects/"+project+"/services/web", map[string]any{"nextCacheRedis": "cache"}, nil)
	one := app.deploy(t)
	s := app.live()
	redis := func(id string, args ...string) string {
		t.Helper()
		return dockerOut(t, append([]string{"exec", data.Container(id), "sh", "-c", `REDISCLI_AUTH=$REDIS_PASSWORD exec redis-cli --raw "$@"`, "sh"}, args...)...)
	}
	redis(db.ID, "SET", "own", "data")
	values := func() [3]string {
		return [3]string{s.val(t, "/data", "fetch"), s.val(t, "/data", "fn"), s.val(t, "/legacy/kept", "legacy kept")}
	}
	want := values()
	if n := redis(db.ID, "DBSIZE"); n != "1" {
		t.Errorf("%s keys while the entries are on probation, want the app's own", n)
	}
	time.Sleep(61 * time.Second)
	check := func(when string) {
		t.Helper()
		if got := values(); got != want {
			t.Errorf("%s: got %v, want %v", when, got, want)
		}
	}
	check("after probation")
	check("from Redis")
	keys := strings.Fields(redis(db.ID, "--scan"))
	if len(keys) != 1+3+2 { // own, three entries, the index
		t.Errorf("keys in Redis: %v", keys)
	}
	for _, k := range keys {
		if ttl := redis(db.ID, "TTL", k); k != "own" && (!strings.HasPrefix(k, "hanrel:next:") || strings.HasPrefix(ttl, "-")) {
			t.Errorf("key %s, TTL %s", k, ttl)
		}
	}

	app.release(t, "one", "two")
	app.deploy(t)
	if got := values(); got[0] != want[0] || got[1] != want[1] || got[2] == want[2] {
		t.Errorf("after a redeploy: %v, want the data of %v and another page", got, want)
	}
	want = values()

	// Slow (accepts, never answers), then down: pages keep coming, quickly.
	for _, away := range [][2]string{{"pause", "unpause"}, {"stop", "start"}} {
		dockerOut(t, away[0], data.Container(db.ID))
		for i := range 10 {
			start := time.Now()
			s.val(t, "/data", "fn")
			if took := time.Since(start); took > 3*time.Second {
				t.Errorf("Redis after docker %s: request %d took %v", away[0], i, took)
			}
		}
		app.container(t, one).post(t, "/api/revalidate?tag=data") // on the old container
		fresh := s.val(t, "/data", "fn")
		differs(t, "invalidated while Redis is away", fresh, want[1])
		dockerOut(t, away[1], data.Container(db.ID))
		time.Sleep(6 * time.Second) // the client rests for 5
		// It still holds the invalidated entry, which must count as a miss.
		differs(t, "once Redis is back, with the old entry in it", s.val(t, "/data", "fn"), want[1])
		want = values()
		check("and it settles")
	}
	same(t, "the app's own key", redis(db.ID, "GET", "own"), "data")

	redis(db.ID, "FLUSHALL")
	for range 3 {
		values() // an empty Redis is a miss
	}
	pv := app.preview(t, "feat", app.commitOn(t, "feat"))
	differs(t, "a preview's data", pv.val(t, "/data", "fn"), s.val(t, "/data", "fn"))
}

// commitOn makes branch from main and returns its head.
func (a *nextApp) commitOn(t *testing.T, branch string) string {
	t.Helper()
	git(t, a.src, "checkout", "-q", "-b", branch)
	sha := a.release(t, "two", branch)
	git(t, a.src, "checkout", "-q", "main")
	return sha
}

// Next 16's cache components: "use cache" and "use cache: remote".
func TestNextCacheComponents(t *testing.T) {
	if nextVersion(t) != "16" {
		t.Skip("Next 16 only")
	}
	app := newNextApp(t, "next16-components")
	one := app.deploy(t)
	s := app.live()
	local, remote := s.val(t, "/", "local"), s.val(t, "/", "remote")
	differs(t, "uncached", s.val(t, "/", "live"), s.val(t, "/", "live"))
	same(t, "use cache", s.val(t, "/", "local"), local)
	same(t, "use cache: remote", s.val(t, "/", "remote"), remote)

	app.h.deploy(t, "/api/deploys/"+one.ID+"/rollback", nil) // the same image in a second container
	old := app.container(t, one)
	same(t, "a second container of the build", s.val(t, "/", "local"), local)
	old.post(t, "/api/revalidate?tag=local")
	fresh := s.val(t, "/", "local")
	differs(t, "after revalidateTag on the other container", fresh, local)
	same(t, "an entry with another tag", s.val(t, "/", "remote"), remote)

	old.post(t, "/api/revalidate?tag=remote&profile=max")
	same(t, "the stale entry is served once more", s.val(t, "/", "remote"), remote)
	for end := time.Now().Add(20 * time.Second); s.val(t, "/", "remote") == remote; time.Sleep(200 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the stale entry was never replaced")
		}
	}
	old.post(t, "/api/revalidate?path=/")
	differs(t, "after revalidatePath", s.val(t, "/", "local"), fresh)

	app.release(t, "one", "two")
	local = s.val(t, "/", "local")
	app.deploy(t)
	if !strings.Contains(s.get(t, "/").body, "release=two") {
		t.Error("the new release is not served")
	}
	differs(t, "a new build", s.val(t, "/", "local"), local)
}

// cleanupNext is cleanup plus the cache volumes of the project's services.
func cleanupNext(t *testing.T, dir, projectID string) {
	t.Helper()
	removeDatabases(t, dir) // before the network goes
	cleanup(t, dir, projectID)
	st, err := store.Open(filepath.Join(dir, "hanrel.db"))
	if err != nil {
		t.Errorf("cleanup: %v", err)
		return
	}
	defer func() { _ = st.Close() }()
	svc, err := st.PrimaryService(projectID)
	if err != nil {
		t.Errorf("cleanup: %v", err)
		return
	}
	out, _ := exec.Command("docker", "volume", "ls", "-q", "--filter", "label=hanrel=1", "--filter", "name=hanrel-next-"+svc.ID).Output() //nolint:gosec // G204: fixed binary, a store generated ID
	for v := range strings.FieldsSeq(string(out)) {
		_ = exec.Command("docker", "volume", "rm", "-f", v).Run() //nolint:gosec // G204: fixed binary, a name docker printed
	}
}
