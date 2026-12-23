package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"sync"
	"time"
)

var ghOwner = regexp.MustCompile(`^[A-Za-z0-9-]{1,39}$`)

const submitJS = `document.getElementById("f").submit();`

var submitHash = func() string {
	sum := sha256.Sum256([]byte(submitJS))
	return base64.StdEncoding.EncodeToString(sum[:])
}()

// The form GitHub's manifest flow needs: a browser POST of field manifest.
var setupPage = template.Must(template.New("setup").Parse(`<!doctype html>
<meta charset="utf-8"><title>hanrel: create the GitHub App</title>
<form id="f" method="post" action="{{.Action}}">
<input type="hidden" name="manifest" value="{{.Manifest}}">
<p>Sending you to GitHub to create the hanrel App. <button type="submit">Continue</button></p>
</form>
<script>` + submitJS + `</script>
`))

// githubSetup runs the manifest flow on ln (a 127.0.0.1 listener): it serves
// a page that posts the manifest to GitHub, waits for GitHub's redirect to
// /callback with the state it generated, and hands the code to the server,
// which converts and stores the App. The code is a credential: it is never
// printed.
func (c *client) githubSetup(ln net.Listener, org string, timeout time.Duration) error {
	defer func() { _ = ln.Close() }()
	self := ln.Addr().String()
	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	state := hex.EncodeToString(raw)
	var manifest json.RawMessage
	if err := c.call("GET", "/api/github/manifest?"+url.Values{"redirect": {"http://" + self + "/callback"}}.Encode(), nil, &manifest); err != nil {
		return err
	}
	action := "https://github.com/settings/apps/new"
	if org != "" {
		action = "https://github.com/organizations/" + org + "/settings/apps/new"
	}
	action += "?state=" + state

	codes := make(chan string, 1)
	var once sync.Once
	mux := http.NewServeMux()
	// A page on another origin can reach this port by DNS rebinding, but
	// then the Host header is its own name: answer only to our address.
	local := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Host != self {
				http.Error(w, "wrong host", http.StatusBadRequest)
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("GET /{$}", local(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'sha256-"+submitHash+"'; form-action https://github.com")
		w.Header().Set("Referrer-Policy", "no-referrer")
		_ = setupPage.Execute(w, map[string]string{"Action": action, "Manifest": string(manifest)}) // the browser went away
	}))
	mux.HandleFunc("GET /callback", local(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		code := q.Get("code")
		if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(state)) != 1 || code == "" {
			http.Error(w, "state mismatch: start again with hanrel github setup", http.StatusBadRequest)
			return
		}
		sent := false
		once.Do(func() { codes <- code; sent = true })
		if !sent {
			http.Error(w, "this setup already received a code", http.StatusConflict)
			return
		}
		_, _ = fmt.Fprintln(w, "hanrel received GitHub's answer. Return to the terminal.") // the browser went away
	}))
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx) // only the local page server; nothing to report
	}()
	if _, err := fmt.Fprintf(c.out, "Open http://%s/ in a browser on this machine and click \"Create GitHub App\" (waiting %s).\n", self, timeout); err != nil {
		return err
	}
	var code string
	select {
	case code = <-codes:
	case err := <-errc:
		return fmt.Errorf("local setup server: %w", err)
	case <-time.After(timeout):
		return errors.New("timed out waiting for GitHub; run hanrel github setup again")
	}
	var out struct {
		AppID      int64  `json:"appId"`
		Slug       string `json:"slug"`
		InstallURL string `json:"installUrl"`
	}
	if err := c.call("POST", "/api/github/app", map[string]string{"code": code}, &out); err != nil {
		return err
	}
	_, err := fmt.Fprintf(c.out, "Created GitHub App %s (id %d). Install it on your repos:\n%s\nthen run: hanrel github link PROJECT OWNER/REPO\n", out.Slug, out.AppID, out.InstallURL)
	return err
}

// githubCommand runs hanrel github setup|link|assign.
func (c *client) githubCommand(sub string, args []string) error {
	fs := newFlagSet("github " + sub)
	switch sub {
	case "setup":
		org := fs.String("org", "", "")
		pos, err := parseArgs(fs, args)
		if err != nil {
			return err
		}
		if len(pos) != 0 || (*org != "" && !ghOwner.MatchString(*org)) {
			return fmt.Errorf("%w: hanrel github setup [--org ORG] (ORG: 1 to 39 letters, digits or hyphens)", errUsage)
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return err
		}
		return c.githubSetup(ln, *org, 10*time.Minute)
	case "link":
		pos, err := parseArgs(fs, args)
		if err != nil {
			return err
		}
		if len(pos) != 2 {
			return fmt.Errorf("%w: hanrel github link PROJECT OWNER/REPO", errUsage)
		}
		return c.show("PUT", "/api/projects/"+esc(pos[0])+"/github", map[string]string{"repo": pos[1]})
	case "assign":
		pos, err := parseArgs(fs, args)
		if err != nil {
			return err
		}
		if len(pos) != 2 {
			return fmt.Errorf("%w: hanrel github assign INSTALLATION_ID TEAM", errUsage)
		}
		if id, err := strconv.ParseInt(pos[0], 10, 64); err != nil || id <= 0 {
			return fmt.Errorf("%w: INSTALLATION_ID must be a positive number", errUsage)
		}
		return c.show("PUT", "/api/github/installations/"+esc(pos[0])+"/team", map[string]string{"team": pos[1]})
	}
	return fmt.Errorf("%w: hanrel github setup|link|assign", errUsage)
}
