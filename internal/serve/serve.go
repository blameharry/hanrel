// Package serve runs the hanrel daemon: the proxy, the deployer and the API
// over one data directory. cmd/hanrel parses flags into Options; the e2e test
// calls Run in process with pre-opened listeners.
package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	goruntime "runtime"
	"strings"
	"sync"
	"time"

	"github.com/caddyserver/certmagic"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/libdns/cloudflare"
	"github.com/libdns/libdns"

	"github.com/blameharry/hanrel/internal/alerts"
	"github.com/blameharry/hanrel/internal/api"
	"github.com/blameharry/hanrel/internal/build"
	"github.com/blameharry/hanrel/internal/data"
	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/domains"
	"github.com/blameharry/hanrel/internal/egress"
	"github.com/blameharry/hanrel/internal/ghsync"
	"github.com/blameharry/hanrel/internal/github"
	"github.com/blameharry/hanrel/internal/proxy"
	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
	"github.com/blameharry/hanrel/internal/validate"
	"github.com/blameharry/hanrel/internal/web"
)

// Options are hanrel serve's flags, already validated by the caller.
type Options struct {
	DataDir, BaseDomain          string
	HTTPAddr, HTTPSAddr, APIAddr string
	TLS                          bool
	Email                        string
	AllowRootful                 bool
	// GitHubPoll polls GitHub instead of receiving webhooks, every
	// GitHubPollInterval (0 means 30 s, under 10 s is refused).
	GitHubPoll         bool
	GitHubPollInterval time.Duration
	// Internal is for a box the internet cannot reach: certificates by
	// DNS-01 only, and GitHub is polled whatever GitHubPoll says.
	Internal bool
	// RemoveUnknown stops and removes every hanrel container the database does
	// not know, even if it may be the wrong database (see evictOrphans).
	RemoveUnknown bool
	// Version is the release the dashboard shows.
	Version string
	// PreviewDomain is where preview hosts live; "" means BaseDomain.
	PreviewDomain string
	// PreviewPostgresGB is how much disk the Postgres a project's previews
	// share may use, in GiB; 0 is data.DefaultPreviewDisk.
	PreviewPostgresGB int64
	// CA overrides the ACME directory (Let's Encrypt production): tests,
	// and a staging run before production.
	CA string

	// Test only; cmd/hanrel never sets these. AllowLocal lets builds use
	// absolute local repo paths. A non nil listener replaces its address.
	AllowLocal                bool
	HTTPListener, APIListener net.Listener
	// GitCAFile (with AllowLocal) makes builds trust the fake GitHub's cert.
	GitCAFile string
	// GitHubAPI replaces api.github.com (its BaseURL and HTTP client are
	// used), for tests against githubtest.
	GitHubAPI *github.Client
	// Deployer, when set, is called with serve's deployer before Restore,
	// so a test can drive deploys (previews) no API route starts yet.
	Deployer func(*deploy.Deployer)
	// Alerts, when set, is called with what sends alerts before it runs, so a
	// test can have a webhook server of its own.
	Alerts func(*alerts.Manager)
}

// Run serves until ctx ends or a server fails. The proxy listens before
// Restore, so restored apps are routed one by one as they come back; the API
// starts after Restore, so no deploy can race it.
func Run(ctx context.Context, o Options) error {
	o.GitHubPoll = o.GitHubPoll || o.Internal
	poll, err := pollInterval(o.GitHubPoll, o.GitHubPollInterval)
	if err != nil {
		return err
	}
	previewDomain, err := PreviewDomain(o.BaseDomain, o.PreviewDomain)
	if err != nil {
		return err
	}
	if previewDomain != o.BaseDomain && (strings.HasSuffix(previewDomain, "."+o.BaseDomain) || strings.HasSuffix(o.BaseDomain, "."+previewDomain)) {
		// ponytail: catches nesting only, not siblings under one registrable
		// domain (that needs the public suffix list); the README says so.
		slog.Warn("the preview domain is inside the base domain or contains it, so preview code can still set cookies production receives; use a separate registrable domain", "preview", previewDomain, "base", o.BaseDomain)
	}
	born := time.Now()
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	if err := os.MkdirAll(o.DataDir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(o.DataDir, 0o700); err != nil { //nolint:gosec // a directory needs the x bit; 0700 is owner only
		return err
	}
	unlock, err := lockDataDir(o.DataDir)
	if err != nil {
		return err
	}
	defer unlock() // last: after everything that writes there
	st, err := store.Open(filepath.Join(o.DataDir, "hanrel.db"))
	if err != nil {
		return err
	}
	settled := true // false: a deploy outlived the shutdown wait and still writes
	defer func() {  // runs after every server and deploy has stopped
		if settled {
			_ = st.Close()
		}
	}()
	key, err := loadKey(st, filepath.Join(o.DataDir, "master.key"))
	if err != nil {
		return err
	}
	dns, dnsToken, err := dnsProvider(st, key)
	if err != nil {
		return err
	}
	if dnsToken != "" {
		// slog's default handler writes through the log package.
		log.SetOutput(secrets.Redactor(log.Writer(), [][]byte{[]byte(dnsToken)}))
	}
	rt, err := runtime.New(ctx)
	if err != nil {
		return err
	}
	warn, err := runtimeCheck(goruntime.GOOS, rt.Rootless(), rt.SeccompProfile(), o.AllowRootful)
	if err != nil {
		return err
	}
	if warn != "" {
		slog.Warn("INSECURE RUNTIME: " + warn)
	}
	if rt.Install, err = InstallID(key); err != nil {
		return err
	}
	rt.Spent = st.Spent
	// Before anything starts, is routed or gets on a network.
	if err := evictOrphans(ctx, st, rt, orphanOptions{install: rt.Install, dataDir: o.DataDir, dedicated: goruntime.GOOS == "linux" && !o.AllowRootful, all: o.RemoveUnknown}); err != nil {
		return err
	}
	listLeftovers := func(ctx context.Context) ([]api.Leftover, error) { return leftovers(ctx, st, rt, rt.Install) }
	var egressCheck func(context.Context) error
	egressNow := &egressState{status: "off"}
	required, warn := egressMode(goruntime.GOOS, rt.Rootless(), o.AllowRootful)
	if required {
		egressCheck = egressNow.record(egressSync(egress.Default(), st, rt))
		if err := egressCheck(ctx); err != nil {
			return fmt.Errorf("%w (see docs/privileges.md, Egress policy)", err)
		}
		go egressResync(ctx, egressCheck, 30*time.Second)
	} else {
		slog.Warn("INSECURE EGRESS: " + warn)
	}
	// Names that predate the preview URL reservations keep working, but
	// another project's preview could land on their production host, so say
	// so once at startup.
	if all, err := st.AllProjects(); err != nil {
		slog.Warn("reserved project name check", "err", err)
	} else {
		for _, p := range all {
			if err := validate.ProjectName(p.Name); err != nil {
				slog.Warn("project name uses a reserved preview form: another project's preview could be served on this project's production host. There is no rename yet; recreate the project under a new name.", "project", p.Name, "err", err)
			}
		}
	}
	// Every build runs in a rootless BuildKit container: its team's for
	// production, its project's for previews, a throwaway one for forks.
	builders := &build.Builders{Runtime: rt, ConfDir: filepath.Join(o.DataDir, "buildkit"), IdleStop: 15 * time.Minute}
	if err := builders.WriteConfig(rt.Rootless()); err != nil {
		return fmt.Errorf("build containers: %w", err)
	}
	if err := builders.Cleanup(ctx); err != nil {
		return fmt.Errorf("remove leftover fork build containers: %w", err)
	}
	go builders.Run(ctx)
	go func() {
		if err := rt.PullHelper(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("pull the helper image; it is tried again when it is needed", "err", err)
		}
	}()
	afterUpdate, err := updating(st, key, o.Version)
	if err != nil {
		return err
	}
	if err := auditServer(st, key, o.running()); err != nil {
		return fmt.Errorf("audit log: %w", err)
	}
	if has, err := st.HasValidToken(); err != nil {
		return err
	} else if !has {
		// Never the token itself: this output lands in journald.
		slog.Warn("no valid API token: create one as the user that runs hanrel serve", "command", "hanrel token bootstrap --data "+o.DataDir)
	}

	router := proxy.NewRouter()
	d := &deploy.Deployer{
		Store:      st,
		Builder:    &build.Builder{Resolve: validate.SystemResolver, AllowLocal: o.AllowLocal, GitCAFile: o.GitCAFile, Runtime: rt, WorkDir: filepath.Join(o.DataDir, "builds"), Builders: builders},
		Runner:     rt,
		Router:     router,
		Key:        key,
		BaseDomain: o.BaseDomain,
		TLS:        o.TLS,
		DataDir:    o.DataDir,
		DrainDelay: 2 * time.Second,
		Egress:     egressCheck,
		Memory:     deploy.MemInfo,
	}
	d.PreviewDomain = previewDomain
	gh := o.GitHubAPI
	if gh == nil {
		gh = &github.Client{BaseURL: "https://api.github.com"}
	}
	// Builds of linked repos fetch with a token from the project's stored installation.
	ctrl := &ghsync.Controller{Store: st, Deployer: d, GitHub: gh, PreviewDomain: d.PreviewDomainName(), MaxBuilds: 2, MaxLive: 10, IdleStop: 7 * 24 * time.Hour}
	if o.TLS { // without it the dashboard is on loopback only
		ctrl.DashboardURL = appURL(true, "", o.HTTPSAddr)("api." + o.BaseDomain)
	}
	d.Tokens = ctrl.Token

	pc := proxy.Config{HTTPAddr: o.HTTPAddr, HTTPSAddr: o.HTTPSAddr, HTTPListener: o.HTTPListener, Email: o.Email, DataDir: o.DataDir, DNS: dns, CA: o.CA, Internal: o.Internal, APIHost: "api." + o.BaseDomain}
	var certs *proxy.Certs
	if o.TLS {
		if dns != nil {
			pc.Wildcards = wildcards(o.BaseDomain, previewDomain)
		} else {
			slog.Warn(noDNSWarning(o))
		}
		if certs, err = proxy.NewCerts(router, pc); err != nil {
			return err
		}
		defer certs.Stop() // after every server has stopped
		if err := certs.Manage(ctx); err != nil {
			return err
		}
	}
	dom := &domains.Manager{Store: st, Router: router, BaseDomain: o.BaseDomain, PreviewDomain: previewDomain, LookupTXT: net.DefaultResolver.LookupTXT, LookupHost: net.DefaultResolver.LookupHost}
	dom.Internal = o.Internal
	if certs != nil {
		dom.Certs, dom.DNS = certs, dns != nil
	}
	d.PointHere = dom.PointHere
	if err := dom.Load(); err != nil {
		return fmt.Errorf("custom domains: %w", err)
	}
	if pc.HTTPListener == nil {
		if pc.HTTPListener, err = net.Listen("tcp", o.HTTPAddr); err != nil {
			return err
		}
	}
	if o.TLS {
		if pc.HTTPSListener, err = net.Listen("tcp", o.HTTPSAddr); err != nil {
			_ = pc.HTTPListener.Close()
			return err
		}
	}
	d.AppURL = appURL(o.TLS, pc.HTTPListener.Addr().String(), o.HTTPSAddr)
	if o.Deployer != nil {
		o.Deployer(d)
	}
	// Before anything can build. The lock on the data directory says that no
	// other serve is building there.
	if n, err := build.SweepWorkDir(filepath.Join(o.DataDir, "builds")); err != nil {
		slog.Error("clear what killed builds left behind", "err", err)
	} else if n > 0 {
		slog.Info("cleared what killed builds left behind", "builds", n)
	}
	router.Starting() // BeginRestore ends it
	if o.TLS {
		router.SetDown(pc.APIHost) // until its handler is set, after the restore
	}
	errc := make(chan error, 3) // two servers and the self check
	go func() { errc <- proxy.Serve(ctx, router, pc, certs) }()

	dbs := &data.Manager{Store: st, Runner: rt, Key: key, Egress: d.CheckEgress, DataDir: o.DataDir, VolumesDir: rt.VolumesDir(), PreviewDisk: o.PreviewPostgresGB << 30}
	d.Data, d.Companions, d.StopIdle, dbs.Awake = dbs, dbs.Companions, dbs.StopIdleServers, d.Awake
	dbs.MemoryFree, dbs.Turn = d.MemoryFree, d.InTurn
	d.DiskFree, dbs.DiskLow = dbs.FreeDisk, d.DiskLow
	go d.RunDisk() // like RunSleep; from before anything is restored
	d.OtherExited = dbs.Exited
	go d.RunExits()
	// In the background: one broken database must not hold up anyone's apps or
	// the API. An app that needs one that is still starting tries again.
	if _, err := dbs.Restore(); err != nil {
		slog.Warn("restore databases", "err", err)
	}
	restoring, err := d.BeginRestore(ctx)
	if errors.Is(err, deploy.ErrHostsUnread) {
		// Before it says that it is ready: an update then puts the old version
		// and its database back.
		stop()
		<-errc // the proxy
		sctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if serr := dbs.Shutdown(sctx); serr != nil {
			slog.Warn("shutdown", "err", serr)
			settled = false
		}
		d.WaitDrains()
		return err
	}
	if err != nil {
		slog.Warn("restore", "err", err)
	}
	// What was live comes back beside everything else, each app for itself: one
	// that does not answer keeps neither the API nor any other app waiting.
	productionDone, previewsDone := make(chan struct{}), make(chan struct{})
	started := make(chan struct{})
	go func() {
		defer close(productionDone)
		if err := restoring.Production(ctx, func() { close(started) }); err != nil && ctx.Err() == nil {
			slog.Warn("restore production", "err", err)
		}
	}()
	go func() {
		defer close(previewsDone)
		<-started // production first; it does not wait for apps that do not answer
		if err := restoring.Previews(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("restore previews", "err", err)
		}
	}()

	leftoversDone := make(chan struct{})
	go func() {
		defer close(leftoversDone)
		logLeftovers(ctx, listLeftovers)
	}()

	go d.RunSleep() // WaitDrains ends it and waits
	go d.RunReconcile(productionDone, previewsDone)
	dbs.StartServers()
	apiSrv := api.New(d, rt)
	apiSrv.Settle, apiSrv.PreviewClosed = ctrl.Settle, ctrl.PreviewClosed
	apiSrv.GitHub, apiSrv.GitHubPoll, apiSrv.Enqueue, apiSrv.Approve, apiSrv.ForkPull, apiSrv.Assign = gh, o.GitHubPoll, ctrl.Enqueue, ctrl.Approve, ctrl.ForkPull, ctrl.Reassign
	apiSrv.Data = dbs
	apiSrv.ProjectGone, apiSrv.DropBuilder = ctrl.ProjectGone, builders.Remove
	if certs != nil {
		apiSrv.EraseCert = certs.Erase
	}
	apiSrv.Web = web.Handler()
	apiSrv.AppURL = d.AppURL
	apiSrv.Domains = dom
	apiSrv.Network = network(o, previewDomain, dns != nil)
	apiSrv.Egress = egressNow.get
	apiSrv.Disk = d.Disk
	apiSrv.Leftovers = listLeftovers
	alarm := &alerts.Manager{Store: st, Key: key, Records: d, DashboardURL: ctrl.DashboardURL, Born: born}
	if alarm.DashboardURL == "" { // reached on the box, or through an SSH tunnel
		alarm.DashboardURL = "http://" + apiAddrOf(o.APIListener, o.APIAddr)
	}
	if o.Alerts != nil {
		o.Alerts(alarm)
	}
	apiSrv.Alerts = alarm
	// Everything that changes something by itself, in the database or outside. If
	// this start is the first after an update it waits until hanrel is ready: an
	// update that goes back takes the database with it, and what was built, posted
	// to GitHub or backed up meanwhile would be known to nobody. Waking what
	// sleeps, serving and repairing go on.
	var acting []<-chan struct{} // ended by ctx
	act := func() {
		do := func(f func()) {
			done := make(chan struct{})
			acting = append(acting, done)
			go func() { defer close(done); f() }()
		}
		do(func() { d.RunCron(ctx) })
		acting = append(acting, ctrl.Start(ctx)) // before the API serves Approve
		// Poll mode lists linked repos every poll; webhook mode (poll 0)
		// reconciles at startup and every 10 minutes: that finds every push
		// whose webhook was refused meanwhile. Both feed ctrl's queue.
		do(func() { ctrl.Poll(ctx, poll) })
		do(func() {
			<-previewsDone
			if err := restoring.CleanUp(ctx); err != nil && ctx.Err() == nil {
				slog.Warn("clean up after the restore", "err", err)
			}
		})
		do(func() { alarm.Run(ctx, productionDone, previewsDone) })
		dbs.StartSchedule()
		if err := apiSrv.ResumeDeletes(); err != nil {
			slog.Error("resume the deletion of projects", "err", err)
		}
	}
	if afterUpdate {
		apiSrv.SetUpdating(true)
	} else {
		dropAnswering(st) // no update asks for it, and by the next stop it is old
		act()
	}
	if o.TLS {
		// Over HTTPS only (port 80 redirects), so a token never crosses the
		// network in the clear. GitHub webhooks arrive here.
		router.SetHandler(pc.APIHost, apiSrv)
	}
	apiLn := o.APIListener
	if apiLn == nil {
		if apiLn, err = net.Listen("tcp", o.APIAddr); err != nil {
			errc <- err
		}
	}
	if apiLn != nil {
		go func() { errc <- serveAPI(ctx, apiSrv, apiLn, certs) }()
	}
	slog.Info("hanrel serving", "api", apiAddrOf(apiLn, o.APIAddr), "http", pc.HTTPListener.Addr().String(), "https", o.HTTPSAddr, "tls", o.TLS)
	readyDone := make(chan struct{})
	wasReady := false // read once readyDone is closed
	go func() {
		defer close(readyDone)
		if apiLn == nil {
			return
		}
		select {
		case <-productionDone:
		case <-ctx.Done():
			return
		}
		addrs := []net.Addr{pc.HTTPListener.Addr(), apiLn.Addr()}
		if pc.HTTPSListener != nil {
			addrs = append(addrs, pc.HTTPSListener.Addr())
		}
		err := selfCheck(ctx, addrs...)
		if err == nil && afterUpdate {
			err = appsAfterUpdate(ctx, st, key, d)
		}
		if err == nil {
			err = markReady(st, key, o.Version)
		}
		if err == nil {
			dropAnswering(st) // of the stop before this start
			err = notifyReady()
		}
		if err != nil {
			if ctx.Err() == nil {
				errc <- err // stops serve: systemd sees a failed start
			}
			return
		}
		wasReady = true
		slog.Info("hanrel is ready: every live app answers or had its time to")
		if afterUpdate {
			act()
			apiSrv.SetUpdating(false)
		}
	}()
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
	// The controller's builds get longer: each stops its container, then has
	// 30 s to finish its check run. The deadlines run side by side.
	bctx, bcancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer bcancel()
	sctx, cancel := context.WithTimeout(bctx, 30*time.Second)
	defer cancel()
	if err := apiSrv.Shutdown(sctx); err != nil {
		slog.Warn("shutdown", "err", err)
		settled = false
	}
	if err := dbs.Shutdown(sctx); err != nil {
		slog.Warn("shutdown", "err", err)
		settled = false
	}
	if !finished(bctx, readyDone) || !finished(bctx, acting...) { // acting is complete once ready is done
		slog.Warn("shutdown: GitHub builds or cron runs still running") // the next start fails any that did not end
		settled = false
	}
	if !finished(bctx, leftoversDone) {
		settled = false
	}
	if !finished(bctx, productionDone, previewsDone) {
		slog.Warn("shutdown: apps still being restored")
		settled = false
	}
	d.WaitDrains() // bounded: no deploy can start a new drain now
	// Not by a version that was never ready: what the one before it kept counts.
	if settled && wasReady {
		if err := recordAnswering(st, key, d); err != nil {
			slog.Warn("record which apps answer, for an update", "err", err)
		}
	}
	return errors.Join(errs...)
}

// finished waits for every done channel to close; false if ctx ends first.
func finished(ctx context.Context, done ...<-chan struct{}) bool {
	for _, d := range done {
		select {
		case <-d:
		case <-ctx.Done():
			return false
		}
	}
	return true
}

var domainRe = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)*[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// PreviewDomain checks --preview-domain and returns the domain previews live
// under: base when preview is empty. It may equal base, never the API host.
func PreviewDomain(base, preview string) (string, error) {
	switch {
	case preview == "":
		return base, nil
	case !domainRe.MatchString(preview):
		return "", errors.New("--preview-domain must be a lowercase domain name")
	case preview == "api."+base:
		return "", errors.New("--preview-domain may not be the API host api." + base)
	}
	return preview, nil
}

// noDNSWarning says what is missing without a DNS provider. The command it
// names works on the database directly: in internal mode nothing, the API
// included, has a certificate yet, so no API call could fix this.
func noDNSWarning(o Options) string {
	what := "preview hosts get no certificate"
	if o.Internal {
		what = "in internal mode no host gets a certificate, the API included, so no HTTPS works"
	}
	return "no DNS provider: " + what + "; as the user that runs serve, run hanrel dns set cloudflare --data " + o.DataDir + " and restart serve"
}

// network describes how o makes the box reachable.
func network(o Options, previewDomain string, dns bool) api.Network {
	n := api.Network{Mode: "public", BaseDomain: o.BaseDomain, PreviewDomain: previewDomain, TLS: o.TLS, GitHub: "webhook", Version: o.Version}
	if o.Internal {
		n.Mode = "internal"
	}
	if o.GitHubPoll {
		n.GitHub = "poll"
	}
	if dns {
		n.DNSProvider = "cloudflare" // the only one dnsProvider knows
	}
	return n
}

// wildcards are the certificates DNS-01 obtains: the base domain's and,
// if different, the preview domain's.
func wildcards(base, preview string) []string {
	w := []string{"*." + base}
	if preview != base {
		w = append(w, "*."+preview)
	}
	return w
}

// dnsProvider builds the stored DNS provider, or returns nil without one.
// Its token comes back too, for the log redactor.
func dnsProvider(st *store.Store, key []byte) (certmagic.DNSProvider, string, error) {
	b, err := st.Setting(key, store.SettingDNS)
	if errors.Is(err, store.ErrNotFound) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	var in struct{ Provider, Token string }
	if err := json.Unmarshal(b, &in); err != nil {
		return nil, "", errors.New("dns setting: not valid JSON") // never the value: it holds the token
	}
	// ponytail: Cloudflare only; another provider is one libdns/<name> import
	// and a case here.
	switch in.Provider {
	case "cloudflare":
		return redactDNS{p: &cloudflare.Provider{APIToken: in.Token}, token: in.Token}, in.Token, nil
	}
	return nil, "", fmt.Errorf("dns setting: unknown provider %q", in.Provider)
}

// redactDNS strips the provider token from every error the provider
// returns, so certmagic's logs and errors never carry it.
type redactDNS struct {
	p     certmagic.DNSProvider
	token string
}

func (r redactDNS) redact(err error) error {
	if err == nil || r.token == "" || !strings.Contains(err.Error(), r.token) {
		return err // keeps the error chain
	}
	return errors.New(strings.ReplaceAll(err.Error(), r.token, "[redacted]"))
}

func (r redactDNS) AppendRecords(ctx context.Context, zone string, recs []libdns.Record) ([]libdns.Record, error) {
	out, err := r.p.AppendRecords(ctx, zone, recs)
	return out, r.redact(err)
}

func (r redactDNS) DeleteRecords(ctx context.Context, zone string, recs []libdns.Record) ([]libdns.Record, error) {
	out, err := r.p.DeleteRecords(ctx, zone, recs)
	return out, r.redact(err)
}

// pollInterval is Poll's interval: 0 (webhook mode) unless poll, then
// interval, 30 s by default and at least ghsync.MinPollInterval.
func pollInterval(poll bool, interval time.Duration) (time.Duration, error) {
	switch {
	case !poll && interval != 0:
		return 0, errors.New("--github-poll-interval requires --github-poll")
	case !poll:
		return 0, nil
	case interval == 0:
		return 30 * time.Second, nil
	case interval < ghsync.MinPollInterval:
		return 0, fmt.Errorf("--github-poll-interval %s is under the %s minimum", interval, ghsync.MinPollInterval)
	}
	return interval, nil
}

// appURL is where an app host is reached: https with TLS, else
// http, with the port unless it is the scheme's own.
func appURL(tls bool, httpAddr, httpsAddr string) func(host string) string {
	scheme, addr, usual := "http", httpAddr, "80"
	if tls {
		scheme, addr, usual = "https", httpsAddr, "443"
	}
	suffix := ""
	if _, port, err := net.SplitHostPort(addr); err == nil && port != usual && port != "" {
		suffix = ":" + port
	}
	return func(host string) string { return scheme + "://" + host + suffix }
}

func apiAddrOf(ln net.Listener, addr string) string {
	if ln != nil {
		return ln.Addr().String()
	}
	return addr
}

// loadKey loads the master key, creating it only while the store holds no
// sealed data: a fresh key could never decrypt existing values, and silently
// replacing a lost key would break every deploy that uses them.
func loadKey(st *store.Store, path string) ([]byte, error) {
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		sealed, err := st.HasSealedData()
		if err != nil {
			return nil, err
		}
		if sealed {
			return nil, fmt.Errorf("master.key missing at %s but the database holds sealed env values; restore it from backup (it is backed up together with hanrel.db)", path)
		}
	}
	return secrets.LoadOrCreateKey(path)
}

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

// egressState is the last egress check's result, for GET /api/network.
type egressState struct {
	mu             sync.Mutex
	status, detail string
}

// record returns sync, keeping each result.
func (s *egressState) record(sync func(context.Context) error) func(context.Context) error {
	return func(ctx context.Context) error {
		err := sync(ctx)
		if err != nil && ctx.Err() != nil {
			return err // cut short: says nothing about the policy
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		switch {
		case err == nil:
			if s.status == "failing" {
				slog.Info("egress policy is enforced again")
			}
			s.status, s.detail = "enforced", ""
		case errors.Is(err, egress.ErrFloor):
			s.status, s.detail = "failing", egress.ErrFloor.Error()+"; "+egress.FloorRepair
		default: // the reason can name networks and paths of the host
			s.status, s.detail = "failing", "the egress policy of builds and containers is not in place; see journalctl -u hanrel on the server"
		}
		return err
	}
}

func (s *egressState) get() (status, detail string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status, s.detail
}

// egressSync checks the egress table, then makes @optin hold the bridges
// of every project that opted in to private ranges (a project whose network
// does not exist yet has no bridge to add). It runs at startup, before
// every build and container start, on every toggle and every 30 s
// (egressResync, which refills @optin after a docker restart).
// Syncs are serialized: concurrent deploys, rollbacks and toggles would
// otherwise race on @optin, and a sync that read the store before a
// revocation could add the bridge back after a later sync removed it.
func egressSync(ns egress.NS, st *store.Store, rt *runtime.Runtime) func(context.Context) error {
	var mu sync.Mutex
	var once sync.Once
	return func(ctx context.Context) error {
		mu.Lock()
		defer mu.Unlock()
		if err := ns.Check(ctx); err != nil {
			return err
		}
		ps, err := st.PrivateEgressProjects()
		if err != nil {
			return fmt.Errorf("egress opt-in: %w", err)
		}
		if err := ns.SyncOptIn(ctx, optInBridges(ctx, ps, rt.BridgeName)); err != nil {
			return err
		}
		// Last, so that an opt-out is applied even without the host floor.
		tested, err := egress.Floor(ctx)
		if err != nil && ctx.Err() == nil {
			// Logged, not returned: the reason names the host's addresses,
			// and a deploy's error is shown to its team.
			slog.Error("host egress floor", "err", err, "repair", egress.FloorRepair)
			return egress.ErrFloor
		}
		if err == nil {
			once.Do(func() { slog.Info("host egress floor works", "tested", tested) })
		}
		return err
	}
}

// bridgeTimeout bounds one network inspect, so a hung dockerd cannot hold
// the egress sync lock (and so every build and container start) forever.
const bridgeTimeout = 30 * time.Second

// optInBridges returns the bridges of the opted-in projects ps. A project
// whose network does not exist yet has no bridge to add; one whose inspect
// fails is logged and skipped, so its opt-in stays off (closed) without
// failing the sync, and so every build and start on the box, for everyone.
func optInBridges(ctx context.Context, ps []store.Project, bridge func(context.Context, string) (string, error)) []string {
	bridges := []string{}
	for _, p := range ps {
		bctx, cancel := context.WithTimeout(ctx, bridgeTimeout)
		b, err := bridge(bctx, deploy.Network(p))
		cancel()
		switch {
		case cerrdefs.IsNotFound(err):
		case err != nil:
			slog.Warn("egress opt-in: skipping project, its private egress stays off until a later sync", "project", p.Name, "err", err)
		default:
			bridges = append(bridges, b)
		}
	}
	return bridges
}

// egressResync re-runs sync every interval until ctx ends, logging failures.
// A docker restart empties @optin (fail closed); this refills it without
// waiting for the next deploy, toggle or serve restart.
// ponytail: a 30 s poll, so an opted-in app can lose private egress for up
// to 30 s after a docker restart; watch the docker events stream if that
// matters.
func egressResync(ctx context.Context, sync func(context.Context) error, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := sync(ctx); err != nil && ctx.Err() == nil {
				slog.Error("EGRESS POLICY NOT ENFORCED: builds and deploys are refused, running apps keep running", "err", err)
			}
		}
	}
}

// egressMode decides whether serve requires the egress policy: only on Linux
// with a rootless daemon, where install/egress loads it. A rootful daemon
// (--allow-rootful, CI only) and dev Macs run without it, with a warning.
func egressMode(goos string, rootless, allowRootful bool) (required bool, warning string) {
	switch {
	case goos == "linux" && rootless:
		return true, ""
	case goos != "linux":
		return false, "the egress policy is not enforced on " + goos + ": builds and containers can reach cloud metadata and private networks. Development only."
	case allowRootful:
		return false, "--allow-rootful: the egress policy is not enforced: builds and containers can reach cloud metadata and private networks. Use this in CI only."
	}
	return false, "the egress policy is not enforced: the Docker daemon is not rootless"
}

// serveAPI serves h until ctx ends. With TLS (needed for a non loopback
// address) it shares the proxy's certificates: api.<base> gets the
// "*.<base>" wildcard when there is one, otherwise its own certificate on
// demand, whose HTTP-01 challenge the proxy's port 80 answers.
func serveAPI(ctx context.Context, h http.Handler, ln net.Listener, certs *proxy.Certs) error {
	// No WriteTimeout: it would cut off log streams.
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second}
	errc := make(chan error, 1)
	if certs != nil {
		srv.TLSConfig = certs.TLSConfig()
		go func() { errc <- srv.ServeTLS(ln, "", "") }()
	} else {
		go func() { errc <- srv.Serve(ln) }()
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
