// Command hanrel is the hanrel daemon (hanrel serve) and its API client.
package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/blameharry/hanrel/internal/serve"
	"github.com/blameharry/hanrel/internal/store"
)

const usage = `usage:
  hanrel serve --data DIR --base-domain D [--http :80] [--https :443] [--api 127.0.0.1:7070] [--tls --email E] [--allow-rootful] [--github-poll [--github-poll-interval 30s]] [--preview-domain D] [--internal]
  hanrel detect-mode --base-domain D --email E   (prints public or internal; needs port 443 free)
  hanrel token bootstrap --data DIR [--force]   (run as the user hanrel serve runs as; prints a new admin token once)
  hanrel dns set cloudflare --data DIR           (the same user; API token read from stdin, before or without a running serve)
  hanrel snapshot --data DIR FILE                (the same user: copy the database to a new file, also while serve runs; master.key is not in it)
  hanrel version
  hanrel update [--version vX.Y.Z]               (as root: verify and switch to a newer release; reverts by itself if it is not healthy)

client (HANREL_TOKEN required, HANREL_URL defaults to http://127.0.0.1:7070):
  hanrel project create NAME --repo URL [--branch main] [--port 3000]
  hanrel project list
  hanrel project set NAME [--private-egress=true|false] [--fork-preview-env=true|false] [--branch B]
      --branch sets the production branch (owner only); it deploys at the next push to B, or with hanrel deploy
  hanrel project delete NAME [--confirm NAME] [--skip-final-backup]   (owner only)
      deletes everything of the project but its database backups, after a last one of each; hanrel project list shows how it goes
  hanrel service list NAME
  hanrel service create NAME SERVICE [--type web|private|worker|cron|static] [settings] [-- COMMAND ARG...]
  hanrel service set NAME SERVICE [settings] [-- COMMAND ARG...]   (applies at the next deploy)
      settings: --port N --health-path P --cpu-millis N --memory-mb N --pids N (0 is the default)
                --root-dir DIR --dockerfile FILE --drain-seconds N --disk-path PATH
                --schedule "M H DOM MON DOW" (cron, UTC) --timeout-seconds N --previews (cron) --publish-path DIR (static)
  hanrel service set NAME SERVICE --preview-seed -- COMMAND ARG...   (run once in each new preview that has a database)
  hanrel service delete NAME SERVICE [--delete-disk]
  hanrel db list NAME
  hanrel db preview-servers NAME            (the Postgres the project's previews share: disk used, and why it is stopped)
  hanrel db create NAME DB --engine postgres|redis [--version N] [--services a,b|none] [--from-backup ID] [settings]
      gives the services (default web) DATABASE_URL or REDIS_URL from their next deploy
      settings: --cpu-millis N --memory-mb N --pids N --backups N (scheduled backups to keep; 0 is the default)
                --preview-copy=true|false (new previews start with a copy of the newest backup, never forks)
  hanrel db set NAME DB [settings]          (a changed limit restarts the database)
  hanrel db delete NAME DB [--confirm DB] [--skip-final-backup]
  hanrel db backup NAME DB
  hanrel db backups NAME [DB]
  hanrel db restore NAME DB BACKUP_ID [--confirm DB]   (backs up what it replaces first)
  hanrel db restores NAME DB                (how each restore went)
  hanrel db delete-backup NAME BACKUP_ID
  hanrel db kept                            (the backups of the team's deleted projects; --from-backup takes them too, owner only)
  hanrel db delete-kept BACKUP_ID [--confirm BACKUP_ID] [--keep-copy]   (--keep-copy: not in the bucket, as when that is gone)
  hanrel db volumes NAME DB                 (volumes set aside: why, and how big)
  hanrel db delete-volume NAME DB VOLUME [--confirm DB]   (owner only)
  hanrel db bucket NAME [--remove | --endpoint https://HOST --region R --bucket B --access-key K [--prefix P]]
      copies every backup to an S3 compatible bucket; the secret key is read from stdin
  hanrel db links NAME [--service S]
  hanrel db link NAME DB KEY [--service S] [--property url|host|port|user|password|database]
  hanrel db unlink NAME KEY [--service S]
  hanrel deploy NAME [--service S] [--ref R] [--wait]
  hanrel deploy NAME --dir DIR [--wait]          (upload a local directory to a preview of your own)
  hanrel deploy NAME --dir DIR --prod [--service S] [--wait]
  hanrel deploy NAME --all [--ref R] [--wait]    (apply hanrel.yaml at that ref and deploy every service)
  hanrel blueprint export NAME                   (print the project's services as a hanrel.yaml)
  hanrel blueprint check [FILE]                  (check ./hanrel.yaml, or FILE; needs no server)
  hanrel deploys NAME [--service S]
  hanrel rollback DEPLOY_ID
  hanrel run NAME SERVICE                   (start a cron service now)
  hanrel runs NAME SERVICE [--preview]
  hanrel logs DEPLOY_ID [--build] [-f]
  hanrel logs RUN_ID [-f]
  hanrel env set NAME KEY [--service S] [--preview] [--allow-empty]   (value read from stdin; KEY=VALUE works but exposes it in argv)
  hanrel env list NAME [--service S]        (keys only)
  hanrel env rm NAME KEY [--service S] [--preview]
  hanrel env links NAME [--service S]       (variables that are another service's address)
  hanrel env link NAME KEY OTHER [--service S] [--property url|host|port|hostport]   (KEY is service OTHER's address, in a preview the preview's own)
  hanrel env unlink NAME KEY [--service S]
  hanrel token create [--project NAME] [--name LABEL] --actions a,b [--ttl-days N]
  hanrel token list
  hanrel token revoke ID
  hanrel audit
  hanrel alerts list                        (the team's webhooks: only the host of each URL, and why the last message failed)
  hanrel alerts add [--name N] [--format discord|slack|json] [--kinds deploy,app,database,backup,cron,disk] [--previews]
      tells a Discord, Slack or other webhook what breaks; its https URL is read from stdin (owner only)
  hanrel alerts set ID [--name N] [--format F] [--kinds a,b|none] [--previews=true|false] [--url]   (--url: read a new URL from stdin)
  hanrel alerts test ID                     (send a test message now, and show the answer if it fails)
  hanrel alerts remove ID
  hanrel leftovers                          (box owner: volumes no project has, as after hanrel.db was restored)
  hanrel owner create EMAIL [--name NAME]   (admin token: the box's first user; password read from stdin)
  hanrel user reset EMAIL                   (admin token: print a one-time link to set a new password)
  hanrel github setup [--org ORG]           (box owner: create the GitHub App in your browser)
  hanrel github link NAME OWNER/REPO
  hanrel github assign INSTALLATION_ID TEAM (box owner: let TEAM link repos of that installation)
  hanrel previews list NAME
  hanrel previews close NAME PREVIEW [--confirm PREVIEW]   (ends one preview and deletes its databases and disks; PREVIEW is its label, branch or id)
  hanrel previews close --box PREVIEW       (box owner: the same for a preview of any team that holds up a low disk, by the name hanrel gave)
  hanrel previews approve NAME PR [--sha SHA]  (build exactly that fork PR commit; without --sha, shows the head and asks)
  hanrel domains add NAME HOST [--challenge http-01|dns-01]   (prints the TXT record that proves you own HOST)
  hanrel domains list NAME
  hanrel domains verify NAME HOST
  hanrel domains remove NAME HOST
  hanrel domains release HOST               (box owner: take HOST from the project holding it, so its new owner can verify it)
  hanrel dns set cloudflare                 (box owner: API token read from stdin; restart hanrel serve to apply)
`

// version is set by scripts/build-release.sh.
var version = "dev"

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
		return serveCmd(args[1:])
	}
	if args[0] == "snapshot" {
		return snapshotCmd(args[1:])
	}
	if args[0] == "update" {
		return updateCmd(args[1:], out, errOut)
	}
	if args[0] == "detect-mode" {
		return detectModeCmd(args[1:], out, errOut)
	}
	if len(args) > 1 && args[0] == "token" && args[1] == "bootstrap" {
		return tokenBootstrapCmd(args[2:], out, errOut)
	}
	if len(args) > 1 && args[0] == "dns" && args[1] == "set" && slices.ContainsFunc(args, isDataFlag) {
		return dnsSetLocalCmd(args[2:], in)
	}
	if args[0] == "version" || args[0] == "--version" {
		_, err := fmt.Fprintln(out, version)
		return err
	}
	if args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		_, err := io.WriteString(out, usage)
		return err
	}
	if len(args) > 1 && args[0] == "blueprint" && args[1] == "check" {
		return checkBlueprint(args[2:], out)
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

func serveCmd(args []string) error {
	fs := newFlagSet("serve")
	data := fs.String("data", "", "data directory (absolute)")
	baseDomain := fs.String("base-domain", "", "apps are served at <project>.<base-domain>")
	httpAddr := fs.String("http", ":80", "proxy HTTP address")
	httpsAddr := fs.String("https", ":443", "proxy HTTPS address")
	apiAddr := fs.String("api", "127.0.0.1:7070", "API address")
	useTLS := fs.Bool("tls", false, "obtain certificates on demand with ACME")
	email := fs.String("email", "", "ACME account email")
	allowRootful := fs.Bool("allow-rootful", false, "allow a rootful Docker daemon (CI only)")
	githubPoll := fs.Bool("github-poll", false, "poll GitHub instead of receiving webhooks (no public API needed)")
	githubPollInterval := fs.Duration("github-poll-interval", 0, "with --github-poll, how often to poll (default 30s, minimum 10s)")
	internal := fs.Bool("internal", false, "the internet cannot reach this box: certificates by DNS-01 only, and GitHub is polled")
	previewDisk := fs.Int64("preview-postgres-gb", 10, "disk the Postgres a project's previews share may use, in GiB; over it that server is stopped")
	removeUnknown := fs.Bool("remove-unknown-containers", false, "stop and remove every hanrel container the database in --data does not know, and keep their volumes; for one start")
	previewDomain := fs.String("preview-domain", "", "previews are served at <label>.<preview-domain> (default: the base domain)")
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
	if *previewDisk < 1 || *previewDisk > 1<<20 {
		return fmt.Errorf("%w: --preview-postgres-gb must be 1 to %d", errUsage, 1<<20)
	}
	if _, err := serve.PreviewDomain(*baseDomain, *previewDomain); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	if err := checkAPIAddr(*apiAddr, *useTLS); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	if *useTLS && *email == "" {
		return fmt.Errorf("%w: --tls requires --email", errUsage)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return serve.Run(ctx, serve.Options{
		PreviewPostgresGB: *previewDisk,
		RemoveUnknown:     *removeUnknown,
		DataDir:           *data, BaseDomain: *baseDomain,
		HTTPAddr: *httpAddr, HTTPSAddr: *httpsAddr, APIAddr: *apiAddr,
		TLS: *useTLS, Email: *email, AllowRootful: *allowRootful, GitHubPoll: *githubPoll,
		GitHubPollInterval: *githubPollInterval, PreviewDomain: *previewDomain, Internal: *internal, Version: version,
	})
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
		return nil, fmt.Errorf("%w: HANREL_TOKEN is not set; create the admin token with `hanrel token bootstrap`, or one with `hanrel token create`", errUsage)
	}
	return &client{base: strings.TrimSuffix(base, "/"), token: tok, in: in, out: out, errOut: errOut, hc: &http.Client{}}, nil
}

func (c *client) request(method, path string, in any) (*http.Response, error) {
	if in == nil {
		return c.send(method, path, "", nil)
	}
	b, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	return c.send(method, path, "application/json", bytes.NewReader(b))
}

// send makes one API request; an answer of 300 or more is an error.
func (c *client) send(method, path, contentType string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequest(method, c.base+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.hc.Do(req) //nolint:gosec // G704: the URL is the operator's own HANREL_URL, checked by checkClientURL
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		defer func() { _ = resp.Body.Close() }()
		var e struct{ Error string }
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		switch {
		case json.Unmarshal(raw, &e) == nil && e.Error != "":
		case bytes.Contains(raw, []byte("HTTP request to an HTTPS server")):
			// Go's answer on a TLS port: serve --tls serves the API over
			// HTTPS on every address, loopback included.
			e.Error = "this API serves HTTPS (hanrel serve --tls); set HANREL_URL=https://api.<base-domain>"
		default:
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
	case name == "project set":
		private := fs.String("private-egress", "", "")
		forkEnv := fs.String("fork-preview-env", "", "")
		branch := fs.String("branch", "", "")
		pos, err := parseArgs(fs, args[2:])
		if err != nil {
			return err
		}
		in := map[string]any{}
		if *branch != "" {
			in["branch"] = *branch
		}
		for flag, field := range map[*string]string{private: "privateEgress", forkEnv: "forkPreviewEnv"} {
			if *flag == "" {
				continue
			}
			on, perr := strconv.ParseBool(*flag)
			if perr != nil {
				err = perr
			}
			in[field] = on
		}
		if len(pos) != 1 || err != nil || len(in) == 0 {
			return fmt.Errorf("%w: hanrel project set NAME [--private-egress=true|false] [--fork-preview-env=true|false] [--branch B]", errUsage)
		}
		if err := c.show("PATCH", "/api/projects/"+esc(pos[0]), in); err != nil {
			return err
		}
		if in["privateEgress"] == true {
			_, _ = fmt.Fprintf(c.errOut, "warning: %s's containers can now reach private network ranges (your VPC and other hosts). Cloud metadata and this host stay blocked, and builds stay blocked.\n", pos[0])
		}
		if in["forkPreviewEnv"] == true {
			_, _ = fmt.Fprintf(c.errOut, "warning: code from fork pull requests to %s (anyone on GitHub, once approved) will now see %s's preview env vars.\n", pos[0], pos[0])
		}
		return nil
	case name == "project delete":
		confirm := fs.String("confirm", "", "")
		skip := fs.Bool("skip-final-backup", false, "")
		pos, err := parseArgs(fs, args[2:])
		if err != nil {
			return err
		}
		if err := need(1, pos, "project delete NAME [--confirm NAME] [--skip-final-backup]"); err != nil {
			return err
		}
		if err := c.confirmName(pos[0], confirm, "deletes project "+pos[0]+" with its services, previews, databases, disks and history"); err != nil {
			return err
		}
		return c.show("DELETE", "/api/projects/"+esc(pos[0])+"?"+url.Values{"confirm": {pos[0]}, "skipFinalBackup": {strconv.FormatBool(*skip)}}.Encode(), nil)
	case args[0] == "db" && len(args) > 1:
		return c.dbCommand(args[1], args[2:])
	case name == "blueprint export":
		pos, err := parseArgs(fs, args[2:])
		if err != nil {
			return err
		}
		if err := need(1, pos, "blueprint export NAME"); err != nil {
			return err
		}
		resp, err := c.request("GET", projectPath(pos[0], "")+"/blueprint", nil)
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		_, err = io.Copy(c.out, resp.Body)
		return err
	case args[0] == "service" && len(args) > 1:
		return c.serviceCommand(args[1], args[2:])
	case args[0] == "deploy":
		service := fs.String("service", "", "")
		ref := fs.String("ref", "", "")
		wait := fs.Bool("wait", false, "")
		all := fs.Bool("all", false, "")
		dir := fs.String("dir", "", "")
		prod := fs.Bool("prod", false, "")
		pos, err := parseArgs(fs, args[1:])
		if err != nil {
			return err
		}
		if *all && *service != "" {
			return fmt.Errorf("%w: --all and --service exclude each other", errUsage)
		}
		if err := need(1, pos, "deploy NAME [--service S] [--ref R] [--wait], or deploy NAME --dir DIR [--prod [--service S]] [--wait]"); err != nil {
			return err
		}
		if *dir != "" {
			if *ref != "" || *all || (*service != "" && !*prod) {
				return fmt.Errorf("%w: --dir takes no --ref or --all, and --service only with --prod", errUsage)
			}
			return c.deployDir(pos[0], *dir, *service, *prod, *wait)
		}
		if *prod {
			return fmt.Errorf("%w: --prod goes with --dir; a deploy of a ref is always to production", errUsage)
		}
		in := map[string]string{}
		if *ref != "" {
			in["ref"] = *ref
		}
		if *all {
			return c.release(pos[0], in, *wait)
		}
		var dep store.Deploy
		if err := c.call("POST", projectPath(pos[0], *service)+"/deploys", in, &dep); err != nil {
			return err
		}
		if *wait {
			return c.wait(dep.ID)
		}
		return c.print(dep)
	case args[0] == "deploys":
		service := fs.String("service", "", "")
		pos, err := parseArgs(fs, args[1:])
		if err != nil {
			return err
		}
		if err := need(1, pos, "deploys NAME [--service S]"); err != nil {
			return err
		}
		return c.show("GET", projectPath(pos[0], *service)+"/deploys", nil)
	case args[0] == "rollback":
		pos, err := parseArgs(fs, args[1:])
		if err != nil {
			return err
		}
		if err := need(1, pos, "rollback DEPLOY_ID"); err != nil {
			return err
		}
		return c.show("POST", "/api/deploys/"+esc(pos[0])+"/rollback", nil)
	case args[0] == "run" || args[0] == "runs":
		preview := fs.Bool("preview", false, "")
		pos, err := parseArgs(fs, args[1:])
		if err != nil {
			return err
		}
		if err := need(2, pos, args[0]+" NAME SERVICE"); err != nil {
			return err
		}
		if *preview {
			if args[0] == "run" {
				return fmt.Errorf("%w: hanrel run starts production's service; a preview's runs start on schedule", errUsage)
			}
			return c.show("GET", projectPath(pos[0], pos[1])+"/runs?environment="+store.EnvPreview, nil)
		}
		method := map[string]string{"run": "POST", "runs": "GET"}[args[0]]
		return c.show(method, projectPath(pos[0], pos[1])+"/runs", nil)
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
		if strings.HasPrefix(pos[0], "r_") { // a cron run
			if *buildLog {
				return fmt.Errorf("%w: a run has no build log; use its deploy's", errUsage)
			}
			path := "/api/runs/" + esc(pos[0]) + "/logs"
			if *follow {
				path += "?follow=1"
			}
			return c.logs(path)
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
		preview := fs.Bool("preview", false, "")
		service := fs.String("service", "", "")
		pos, err := parseArgs(fs, args[2:])
		if err != nil {
			return err
		}
		if err := need(2, pos, "env set NAME KEY [--service S] [--preview] [--allow-empty] (value on stdin)"); err != nil {
			return err
		}
		k, v, err := c.envValue(pos[1])
		if err != nil {
			return err
		}
		if v == "" && !*allowEmpty {
			return fmt.Errorf("%w: the value for %s is empty (was stdin closed?); pass --allow-empty to set an empty value", errUsage, k)
		}
		path := projectPath(pos[0], *service) + "/env/" + esc(k)
		if *preview {
			path += "?environment=" + store.EnvPreview
		}
		return c.call("PUT", path, map[string]string{"value": v}, nil)
	case name == "token create":
		project := fs.String("project", "", "")
		actions := fs.String("actions", "", "")
		ttl := fs.Int("ttl-days", 0, "")
		label := fs.String("name", "", "")
		pos, err := parseArgs(fs, args[2:])
		if err != nil {
			return err
		}
		if len(pos) != 0 || *actions == "" {
			return fmt.Errorf("%w: hanrel token create [--project NAME] [--name LABEL] --actions a,b [--ttl-days N]", errUsage)
		}
		return c.show("POST", "/api/tokens", map[string]any{"projectId": *project, "actions": strings.Split(*actions, ","), "ttlDays": *ttl, "name": *label})
	case name == "token list":
		return c.show("GET", "/api/tokens", nil)
	case name == "env list":
		service := fs.String("service", "", "")
		pos, err := parseArgs(fs, args[2:])
		if err != nil {
			return err
		}
		if err := need(1, pos, "env list NAME [--service S]"); err != nil {
			return err
		}
		return c.show("GET", projectPath(pos[0], *service)+"/env", nil)
	case name == "env rm":
		service := fs.String("service", "", "")
		preview := fs.Bool("preview", false, "")
		pos, err := parseArgs(fs, args[2:])
		if err != nil {
			return err
		}
		if err := need(2, pos, "env rm NAME KEY [--service S] [--preview]"); err != nil {
			return err
		}
		path := projectPath(pos[0], *service) + "/env/" + esc(pos[1])
		if *preview {
			path += "?environment=" + store.EnvPreview
		}
		return c.call("DELETE", path, nil, nil)
	case name == "env links", name == "env link", name == "env unlink":
		service := fs.String("service", "", "")
		property := "url"
		if name == "env link" {
			fs.StringVar(&property, "property", property, "")
		}
		pos, err := parseArgs(fs, args[2:])
		if err != nil {
			return err
		}
		want := map[string]int{"env links": 1, "env link": 3, "env unlink": 2}[name]
		if err := need(want, pos, "env links NAME | env link NAME KEY OTHER [--property url|host|port|hostport] | env unlink NAME KEY, each with [--service S]"); err != nil {
			return err
		}
		path := projectPath(pos[0], cmp.Or(*service, store.PrimaryName)) + "/service-links"
		switch name {
		case "env links":
			return c.show("GET", path, nil)
		case "env link":
			err = c.call("PUT", path+"/"+esc(pos[1]), map[string]string{"service": pos[2], "property": property}, nil)
		default:
			err = c.call("DELETE", path+"/"+esc(pos[1]), nil, nil)
		}
		if err == nil {
			_, _ = fmt.Fprintln(c.errOut, "applies at the next deploy")
		}
		return err
	case name == "user reset":
		if len(args) != 3 {
			return fmt.Errorf("%w: hanrel user reset EMAIL", errUsage)
		}
		return c.show("POST", "/api/resets", map[string]string{"email": args[2]})
	case name == "token revoke":
		pos, err := parseArgs(fs, args[2:])
		if err != nil {
			return err
		}
		if err := need(1, pos, "token revoke ID"); err != nil {
			return err
		}
		return c.call("DELETE", "/api/tokens/"+esc(pos[0]), nil, nil)
	case name == "owner create":
		fullName := fs.String("name", "", "")
		pos, err := parseArgs(fs, args[2:])
		if err != nil {
			return err
		}
		if err := need(1, pos, "owner create EMAIL [--name NAME] (password on stdin)"); err != nil {
			return err
		}
		if *fullName == "" {
			*fullName = pos[0]
		}
		b, err := io.ReadAll(io.LimitReader(c.in, 1<<16))
		if err != nil {
			return err
		}
		pw := strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
		return c.show("POST", "/api/setup", map[string]string{"email": pos[0], "name": *fullName, "password": pw})
	case args[0] == "leftovers":
		return c.show("GET", "/api/leftovers", nil)
	case args[0] == "audit":
		return c.show("GET", "/api/audit", nil)
	case args[0] == "github" && len(args) > 1:
		return c.githubCommand(args[1], args[2:])
	case args[0] == "domains" && len(args) > 1:
		return c.domainsCommand(args[1], args[2:])
	case args[0] == "alerts" && len(args) > 1:
		return c.alertsCommand(args[1], args[2:])
	case name == "dns set":
		pos, err := parseArgs(fs, args[2:])
		if err != nil {
			return err
		}
		if err := need(1, pos, "dns set cloudflare (token on stdin)"); err != nil {
			return err
		}
		_, tok, err := c.envValue("token")
		if err != nil {
			return err
		}
		if tok == "" {
			return fmt.Errorf("%w: the token is empty (was stdin closed?)", errUsage)
		}
		return c.show("PUT", "/api/settings/dns", map[string]string{"provider": pos[0], "token": tok})
	case name == "previews list":
		pos, err := parseArgs(fs, args[2:])
		if err != nil {
			return err
		}
		if err := need(1, pos, "previews list NAME"); err != nil {
			return err
		}
		return c.show("GET", "/api/projects/"+esc(pos[0])+"/previews", nil)
	case name == "previews close":
		box := fs.Bool("box", false, "")
		confirm := fs.String("confirm", "", "")
		pos, err := parseArgs(fs, args[2:])
		if err != nil {
			return err
		}
		n := 2
		if *box {
			n = 1
		}
		if err := need(n, pos, "previews close NAME PREVIEW [--confirm PREVIEW], or previews close --box PREVIEW"); err != nil {
			return err
		}
		label, path := pos[n-1], "/api/box/previews/"+esc(pos[n-1])
		if !*box {
			var id string
			if id, label, err = c.findPreview(pos[0], pos[1]); err != nil {
				return err
			}
			path = "/api/projects/" + esc(pos[0]) + "/previews/" + esc(id)
		}
		if err := c.confirmName(label, confirm, "ends preview "+label+" and deletes its databases and disks for good, without a backup. The next push or upload makes it again, empty"); err != nil {
			return err
		}
		return c.call("DELETE", path, nil, nil)
	case name == "previews approve":
		sha := fs.String("sha", "", "")
		pos, err := parseArgs(fs, args[2:])
		if err != nil {
			return err
		}
		if err := need(2, pos, "previews approve NAME PR [--sha SHA]"); err != nil {
			return err
		}
		if *sha == "" {
			if *sha, err = c.confirmHead(pos[0], pos[1]); err != nil {
				return err
			}
		}
		return c.show("POST", "/api/projects/"+esc(pos[0])+"/previews/"+esc(pos[1])+"/approve", map[string]string{"sha": *sha})
	}
	return fmt.Errorf("%w: unknown command %q\n%s", errUsage, name, usage)
}

// isTerminal reports whether r is an interactive terminal. A var so tests
// can stand in for a TTY.
var isTerminal = func(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// printable drops control and format characters (terminal escapes, bidi
// overrides) from GitHub user text before it reaches the terminal.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
}

// findPreview returns the ID and label of the project's preview that ref names:
// its label, ID or branch. A fork's branch can have the name of the repo's own,
// so a branch must name just one.
func (c *client) findPreview(project, ref string) (id, label string, err error) {
	var all []struct{ ID, Label, Branch string }
	if err := c.call("GET", "/api/projects/"+esc(project)+"/previews", nil, &all); err != nil {
		return "", "", err
	}
	for _, x := range all {
		if x.ID == ref || x.Label == ref {
			return x.ID, x.Label, nil
		}
	}
	var labels []string
	for _, x := range all {
		if x.Branch == ref {
			id, labels = x.ID, append(labels, x.Label)
		}
	}
	switch len(labels) {
	case 0:
		return "", "", fmt.Errorf("%s has no preview %q; hanrel previews list %s shows them", project, ref, project)
	case 1:
		return id, labels[0], nil
	}
	return "", "", fmt.Errorf("%w: several previews are of branch %q, name one by its label: %s", errUsage, ref, strings.Join(labels, ", "))
}

// confirmHead shows fork PR pr's current head commit, head repo, branch,
// author and title, and on a terminal asks to approve that exact commit. It
// returns the commit, so the approval names what the human saw.
func (c *client) confirmHead(project, pr string) (string, error) {
	if !isTerminal(c.in) {
		return "", fmt.Errorf("%w: previews approve needs --sha SHA when stdin is not a terminal", errUsage)
	}
	var head struct{ SHA, HeadRepo, Branch, User, Title, State string }
	if err := c.call("GET", "/api/projects/"+esc(project)+"/previews/"+esc(pr), nil, &head); err != nil {
		return "", err
	}
	_, _ = fmt.Fprintf(c.errOut, "PR %s: %q by %s, from %s branch %s (%s)\nhead %s\napprove %s? [y/N] ",
		pr, printable(head.Title), printable(head.User), printable(head.HeadRepo), printable(head.Branch), printable(head.State), printable(head.SHA), printable(head.SHA))
	line, _ := bufio.NewReader(c.in).ReadString('\n')
	if a := strings.ToLower(strings.TrimSpace(line)); a != "y" && a != "yes" {
		return "", errors.New("not approved")
	}
	return head.SHA, nil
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
		var dep struct {
			store.Deploy
			RuntimeLog bool
		}
		if err := c.call("GET", "/api/deploys/"+esc(id), nil, &dep); err != nil {
			return err
		}
		switch dep.Status {
		case "live":
			return c.print(dep.Deploy)
		case "failed":
			_ = c.print(dep.Deploy) // the error below is what matters
			if dep.RuntimeLog {
				return fmt.Errorf("deploy %s failed: %s\nwhat the app printed: hanrel logs %s", dep.ID, dep.Error, dep.ID)
			}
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
