// Command hanrel is the hanrel daemon (hanrel serve) and its API client.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"syscall"
	"time"

	"github.com/caddyserver/certmagic"

	"github.com/blameharry/hanrel/internal/api"
	"github.com/blameharry/hanrel/internal/build"
	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/proxy"
	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
	"github.com/blameharry/hanrel/internal/validate"
)

const usage = `usage:
  hanrel serve --data DIR --base-domain D [--http :80] [--https :443] [--api 127.0.0.1:7070] [--tls --email E] [--allow-rootful]

client (HANREL_TOKEN required, HANREL_URL defaults to http://127.0.0.1:7070):
  hanrel project create NAME --repo URL [--branch main] [--port 3000]
  hanrel project list
  hanrel deploy NAME [--ref R] [--wait]
  hanrel deploys NAME
  hanrel rollback DEPLOY_ID
  hanrel logs DEPLOY_ID [--build] [-f]
  hanrel env set NAME KEY [--allow-empty]   (value read from stdin; KEY=VALUE works but exposes it in argv)
  hanrel token create [--project NAME] --actions a,b [--ttl-days N]
  hanrel token revoke ID
  hanrel audit
`

// errUsage makes main exit 2.
var errUsage = errors.New("usage")

func main() {
	err := run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	switch {
	case err == nil:
	case errors.Is(err, errUsage):
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	default:
		fmt.Fprintln(os.Stderr, "hanrel:", err)
		os.Exit(1)
	}
}

func run(args []string, in io.Reader, out, errOut io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("%w\n%s", errUsage, usage)
	}
	if args[0] == "serve" {
		return serve(args[1:], out)
	}
	if args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		_, err := io.WriteString(out, usage)
		return err
	}
	c, err := newClient(in, out, errOut)
	if err != nil {
		return err
	}
	return c.command(args)
}

func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

// parseArgs parses flags placed before, between or after positional args and
// returns the positional ones.
func parseArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, fmt.Errorf("%w: %s: %v", errUsage, fs.Name(), err)
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		pos, args = append(pos, args[0]), args[1:]
	}
}

// ---- serve ----

// runtimeCheck decides whether serve may use a Docker daemon. On Linux it
// requires rootless mode and a seccomp profile unless allowRootful (CI only).
// Elsewhere (dev Macs, where Docker runs in a VM) it only warns.
func runtimeCheck(goos string, rootless bool, seccomp string, allowRootful bool) (warning string, err error) {
	var weak []string
	if !rootless {
		weak = append(weak, "not rootless")
	}
	if seccomp == "" || seccomp == "unconfined" {
		weak = append(weak, "without a seccomp profile")
	}
	if len(weak) == 0 {
		return "", nil
	}
	what := "the Docker daemon runs " + strings.Join(weak, " and ")
	switch {
	case goos != "linux":
		return what + "; allowed on " + goos + " for development only", nil
	case allowRootful:
		return "--allow-rootful: " + what + ". User containers lose the rootless and seccomp isolation layers. Use this in CI only.", nil
	}
	return "", errors.New(what + "; hanrel requires rootless Docker with a seccomp profile (see docs/privileges.md), or --allow-rootful for CI")
}

// checkAPIAddr allows a non loopback API address only with TLS.
func checkAPIAddr(addr string, tls bool) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("--api: %w", err)
	}
	if tls || host == "localhost" {
		return nil
	}
	if ip, err := netip.ParseAddr(host); err == nil && ip.IsLoopback() {
		return nil
	}
	return errors.New("--api: binding the API to a non loopback address requires --tls")
}

func checkDataDir(dir string) error {
	if dir == "" || !filepath.IsAbs(dir) {
		return errors.New("--data must be an absolute path")
	}
	return nil
}

func serve(args []string, out io.Writer) error {
	fs := newFlagSet("serve")
	data := fs.String("data", "", "data directory (absolute)")
	baseDomain := fs.String("base-domain", "", "apps are served at <project>.<base-domain>")
	httpAddr := fs.String("http", ":80", "proxy HTTP address")
	httpsAddr := fs.String("https", ":443", "proxy HTTPS address")
	apiAddr := fs.String("api", "127.0.0.1:7070", "API address")
	useTLS := fs.Bool("tls", false, "obtain certificates on demand with ACME")
	email := fs.String("email", "", "ACME account email")
	allowRootful := fs.Bool("allow-rootful", false, "allow a rootful Docker daemon (CI only)")
	if pos, err := parseArgs(fs, args); err != nil {
		return err
	} else if len(pos) > 0 {
		return fmt.Errorf("%w: serve takes no arguments", errUsage)
	}
	if err := checkDataDir(*data); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	if *baseDomain == "" {
		return fmt.Errorf("%w: --base-domain is required", errUsage)
	}
	if err := checkAPIAddr(*apiAddr, *useTLS); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	if *useTLS && *email == "" {
		return fmt.Errorf("%w: --tls requires --email", errUsage)
	}
	if err := os.MkdirAll(*data, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(*data, 0o700); err != nil { //nolint:gosec // a directory needs the x bit; 0700 is owner only
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	st, err := store.Open(filepath.Join(*data, "hanrel.db"))
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }() // process exit follows
	key, err := secrets.LoadOrCreateKey(filepath.Join(*data, "master.key"))
	if err != nil {
		return err
	}
	rt, err := runtime.New(ctx)
	if err != nil {
		return err
	}
	warn, err := runtimeCheck(goruntime.GOOS, rt.Rootless(), rt.SeccompProfile(), *allowRootful)
	if err != nil {
		return err
	}
	if warn != "" {
		slog.Warn("INSECURE RUNTIME: " + warn)
	}
	if err := bootstrapToken(st, out); err != nil {
		return err
	}

	router := proxy.NewRouter()
	d := &deploy.Deployer{
		Store:      st,
		Builder:    &build.Builder{Resolve: validate.SystemResolver},
		Runner:     rt,
		Router:     router,
		Key:        key,
		BaseDomain: *baseDomain,
		DataDir:    *data,
		DrainDelay: 2 * time.Second,
	}
	if err := d.Restore(ctx); err != nil {
		slog.Warn("restore", "err", err)
	}

	apiSrv := api.New(d, rt)
	errc := make(chan error, 2)
	go func() {
		errc <- proxy.Serve(ctx, router, proxy.Config{HTTPAddr: *httpAddr, HTTPSAddr: *httpsAddr, TLS: *useTLS, Email: *email, DataDir: *data})
	}()
	go func() {
		errc <- serveAPI(ctx, apiSrv, *apiAddr, *useTLS, *email, *data, *baseDomain)
	}()
	slog.Info("hanrel serving", "api", *apiAddr, "http", *httpAddr, "https", *httpsAddr, "tls", *useTLS)
	var errs []error
	for range 2 {
		err := <-errc
		// The proxy drain may outlive its deadline when streams stay open.
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() != nil {
			err = nil
		}
		if err != nil {
			errs = append(errs, err)
		}
		stop() // one server ending stops the other
	}
	// Both servers are down: cancel in flight deploys and wait for them before
	// the deferred store close. Restore fails any that did not finish.
	sctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := apiSrv.Shutdown(sctx); err != nil {
		slog.Warn("shutdown", "err", err)
	}
	return errors.Join(errs...)
}

// bootstrapToken creates a default team token with every action when no valid
// (unexpired, unrevoked) token exists, such as on the first start or after
// every token expired, and prints it once. It is never written to disk.
func bootstrapToken(st *store.Store, out io.Writer) error {
	has, err := st.HasValidToken()
	if err != nil || has {
		return err
	}
	plain, saved, err := st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: api.AllActions()})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "Admin token (shown once, expires %s):\n%s\nexport HANREL_TOKEN=<token> to use the CLI.\n", saved.ExpiresAt.Format(time.DateOnly), plain)
	return err
}

// serveAPI serves h until ctx ends. With TLS (needed for a non loopback
// address) it uses an on demand ACME certificate for api.<baseDomain>, sharing
// the proxy's certificate storage so the proxy's port 80 answers challenges.
func serveAPI(ctx context.Context, h http.Handler, addr string, useTLS bool, email, dataDir, baseDomain string) error {
	// No WriteTimeout: it would cut off log streams.
	srv := &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second}
	errc := make(chan error, 1)
	if useTLS {
		var cfg *certmagic.Config
		cache := certmagic.NewCache(certmagic.CacheOptions{
			GetConfigForCert: func(certmagic.Certificate) (*certmagic.Config, error) { return cfg, nil },
		})
		defer cache.Stop()
		cfg = certmagic.New(cache, certmagic.Config{Storage: &certmagic.FileStorage{Path: filepath.Join(dataDir, "certs")}})
		cfg.Issuers = []certmagic.Issuer{certmagic.NewACMEIssuer(cfg, certmagic.ACMEIssuer{CA: certmagic.LetsEncryptProductionCA, Email: email, Agreed: true})}
		if err := cfg.ManageAsync(ctx, []string{"api." + baseDomain}); err != nil {
			return err
		}
		srv.TLSConfig = cfg.TLSConfig()
		srv.TLSConfig.NextProtos = append([]string{"h2", "http/1.1"}, srv.TLSConfig.NextProtos...)
		go func() { errc <- srv.ListenAndServeTLS("", "") }()
	} else {
		go func() { errc <- srv.ListenAndServe() }()
	}
	var err error
	select {
	case <-ctx.Done():
	case err = <-errc:
	}
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if serr := srv.Shutdown(sctx); serr != nil && err == nil && !errors.Is(serr, context.DeadlineExceeded) {
		err = serr
	}
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}

// ---- client ----

type client struct {
	base, token string
	in          io.Reader
	out, errOut io.Writer
	hc          *http.Client
}

// checkClientURL refuses to send a token in plain text off this machine.
func checkClientURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return errors.New("HANREL_URL is not a URL")
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		h := u.Hostname()
		if ip, err := netip.ParseAddr(h); h == "localhost" || (err == nil && ip.IsLoopback()) {
			return nil
		}
		return errors.New("HANREL_URL must use https unless it is a loopback address")
	}
	return errors.New("HANREL_URL must be http or https")
}

func newClient(in io.Reader, out, errOut io.Writer) (*client, error) {
	base := os.Getenv("HANREL_URL")
	if base == "" {
		base = "http://127.0.0.1:7070"
	}
	if err := checkClientURL(base); err != nil {
		return nil, fmt.Errorf("%w: %v", errUsage, err)
	}
	tok := os.Getenv("HANREL_TOKEN")
	if tok == "" {
		return nil, fmt.Errorf("%w: HANREL_TOKEN is not set; use the admin token printed by the first `hanrel serve`, or one from `hanrel token create`", errUsage)
	}
	return &client{base: strings.TrimSuffix(base, "/"), token: tok, in: in, out: out, errOut: errOut, hc: &http.Client{}}, nil
}

func (c *client) request(method, path string, in any) (*http.Response, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.base+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req) //nolint:gosec // G704: the URL is the operator's own HANREL_URL, checked by checkClientURL
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		defer func() { _ = resp.Body.Close() }()
		var e struct{ Error string }
		if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&e) != nil || e.Error == "" {
			e.Error = "no error message"
		}
		return nil, fmt.Errorf("%s: %s", resp.Status, e.Error)
	}
	return resp, nil
}

// call sends in as JSON and decodes the response into out (if not nil).
func (c *client) call(method, path string, in, out any) error {
	resp, err := c.request(method, path, in)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (c *client) print(v any) error {
	enc := json.NewEncoder(c.out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// show calls the API and prints its JSON response.
func (c *client) show(method, path string, in any) error {
	var v any
	if err := c.call(method, path, in, &v); err != nil {
		return err
	}
	return c.print(v)
}

func esc(s string) string { return url.PathEscape(s) }

func (c *client) command(args []string) error {
	name := strings.Join(args[:min(2, len(args))], " ")
	fs := newFlagSet(name)
	need := func(n int, pos []string, form string) error {
		if len(pos) != n {
			return fmt.Errorf("%w: hanrel %s", errUsage, form)
		}
		return nil
	}
	switch {
	case name == "project create":
		repo := fs.String("repo", "", "")
		branch := fs.String("branch", "main", "")
		port := fs.Int("port", 3000, "")
		pos, err := parseArgs(fs, args[2:])
		if err != nil {
			return err
		}
		if err := need(1, pos, "project create NAME --repo URL [--branch main] [--port 3000]"); err != nil || *repo == "" {
			return fmt.Errorf("%w: hanrel project create NAME --repo URL [--branch main] [--port 3000]", errUsage)
		}
		return c.show("POST", "/api/projects", map[string]any{"name": pos[0], "repoUrl": *repo, "branch": *branch, "port": *port})
	case name == "project list":
		return c.show("GET", "/api/projects", nil)
	case args[0] == "deploy":
		ref := fs.String("ref", "", "")
		wait := fs.Bool("wait", false, "")
		pos, err := parseArgs(fs, args[1:])
		if err != nil {
			return err
		}
		if err := need(1, pos, "deploy NAME [--ref R] [--wait]"); err != nil {
			return err
		}
		in := map[string]string{}
		if *ref != "" {
			in["ref"] = *ref
		}
		var dep store.Deploy
		if err := c.call("POST", "/api/projects/"+esc(pos[0])+"/deploys", in, &dep); err != nil {
			return err
		}
		if *wait {
			return c.wait(dep.ID)
		}
		return c.print(dep)
	case args[0] == "deploys":
		pos, err := parseArgs(fs, args[1:])
		if err != nil {
			return err
		}
		if err := need(1, pos, "deploys NAME"); err != nil {
			return err
		}
		return c.show("GET", "/api/projects/"+esc(pos[0])+"/deploys", nil)
	case args[0] == "rollback":
		pos, err := parseArgs(fs, args[1:])
		if err != nil {
			return err
		}
		if err := need(1, pos, "rollback DEPLOY_ID"); err != nil {
			return err
		}
		return c.show("POST", "/api/deploys/"+esc(pos[0])+"/rollback", nil)
	case args[0] == "logs":
		buildLog := fs.Bool("build", false, "")
		follow := fs.Bool("f", false, "")
		pos, err := parseArgs(fs, args[1:])
		if err != nil {
			return err
		}
		if err := need(1, pos, "logs DEPLOY_ID [--build] [-f]"); err != nil {
			return err
		}
		q := url.Values{"type": {"runtime"}}
		if *buildLog {
			q.Set("type", "build")
		}
		if *follow {
			q.Set("follow", "1")
		}
		return c.logs("/api/deploys/" + esc(pos[0]) + "/logs?" + q.Encode())
	case name == "env set":
		allowEmpty := fs.Bool("allow-empty", false, "")
		pos, err := parseArgs(fs, args[2:])
		if err != nil {
			return err
		}
		if err := need(2, pos, "env set NAME KEY [--allow-empty] (value on stdin)"); err != nil {
			return err
		}
		k, v, err := c.envValue(pos[1])
		if err != nil {
			return err
		}
		if v == "" && !*allowEmpty {
			return fmt.Errorf("%w: the value for %s is empty (was stdin closed?); pass --allow-empty to set an empty value", errUsage, k)
		}
		return c.call("PUT", "/api/projects/"+esc(pos[0])+"/env/"+esc(k), map[string]string{"value": v}, nil)
	case name == "token create":
		project := fs.String("project", "", "")
		actions := fs.String("actions", "", "")
		ttl := fs.Int("ttl-days", 0, "")
		pos, err := parseArgs(fs, args[2:])
		if err != nil {
			return err
		}
		if len(pos) != 0 || *actions == "" {
			return fmt.Errorf("%w: hanrel token create [--project NAME] --actions a,b [--ttl-days N]", errUsage)
		}
		return c.show("POST", "/api/tokens", map[string]any{"projectId": *project, "actions": strings.Split(*actions, ","), "ttlDays": *ttl})
	case name == "token revoke":
		pos, err := parseArgs(fs, args[2:])
		if err != nil {
			return err
		}
		if err := need(1, pos, "token revoke ID"); err != nil {
			return err
		}
		return c.call("DELETE", "/api/tokens/"+esc(pos[0]), nil, nil)
	case args[0] == "audit":
		return c.show("GET", "/api/audit", nil)
	}
	return fmt.Errorf("%w: unknown command %q\n%s", errUsage, name, usage)
}

// envValue splits KEY, KEY=- or KEY=VALUE. The first two read the value from
// stdin (one trailing newline stripped) so it never appears in argv or shell
// history; the last still works but warns.
func (c *client) envValue(arg string) (key, value string, err error) {
	key, value, inline := strings.Cut(arg, "=")
	if inline && value != "-" {
		_, _ = fmt.Fprintln(c.errOut, "warning: KEY=VALUE exposes the value in the process list and shell history; use `hanrel env set NAME KEY` with the value on stdin")
		return key, value, nil
	}
	if f, ok := c.in.(*os.File); ok {
		if fi, err := f.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
			_, _ = fmt.Fprintf(c.errOut, "value for %s (end with Ctrl-D):\n", key)
		}
	}
	b, err := io.ReadAll(io.LimitReader(c.in, 1<<20))
	if err != nil {
		return "", "", fmt.Errorf("read value from stdin: %w", err)
	}
	value = strings.TrimSuffix(string(b), "\n")
	return key, strings.TrimSuffix(value, "\r"), nil
}

// wait polls a deploy every 500 ms until it is live or failed.
func (c *client) wait(id string) error {
	for {
		var dep store.Deploy
		if err := c.call("GET", "/api/deploys/"+esc(id), nil, &dep); err != nil {
			return err
		}
		switch dep.Status {
		case "live":
			return c.print(dep)
		case "failed":
			_ = c.print(dep) // the error below is what matters
			return fmt.Errorf("deploy %s failed: %s", dep.ID, dep.Error)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// logs prints the data lines of a server-sent event stream.
func (c *client) logs(path string) error {
	resp, err := c.request("GET", path, nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	isErr := false
	for sc.Scan() {
		line := sc.Text()
		if line == "event: error" {
			isErr = true
			continue
		}
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		if isErr {
			return errors.New(data)
		}
		if _, err := fmt.Fprintln(c.out, data); err != nil {
			return err
		}
	}
	return sc.Err()
}
