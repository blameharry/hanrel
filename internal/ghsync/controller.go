// Package ghsync turns GitHub events into production deploys and previews,
// with a check run per preview build and one edited comment per pull
// request and project.
package ghsync

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/github"
	"github.com/blameharry/hanrel/internal/store"
	"github.com/blameharry/hanrel/internal/validate"
)

const (
	queueSize    = 256
	reportWithin = 30 * time.Second // GitHub writes for a build cancelled by shutdown
	maxRetries   = 5                // of a webhook event GitHub's API failed, 30 s to 8 min apart
	firstRetry   = 30 * time.Second
)

var shaRe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// Controller acts on GitHub events. Set the exported fields, then call Start
// once, before anything can call Approve; Enqueue and Handle may be called
// before or after Start, Poll (which feeds Start's queue) only once started.
type Controller struct {
	Store    *store.Store
	Deployer *deploy.Deployer
	// GitHub is the base client (BaseURL, HTTP, WriteGap). Its App is used
	// when set; otherwise the stored App is loaded on first use.
	GitHub *github.Client
	// PreviewDomain is the domain of preview URLs in check runs and
	// comments; it must equal Deployer.PreviewDomainName().
	PreviewDomain string
	// DashboardURL is where check runs link to; "" links nowhere.
	DashboardURL string
	MaxBuilds    int           // concurrent preview builds box wide; 0 means 2
	MaxLive      int           // live previews per project; 0 means 10
	IdleStop     time.Duration // previews with no push for this long are stopped; 0 means 7 days

	initOnce sync.Once
	queue    chan item
	slots    chan struct{}

	mu      sync.Mutex
	gh      *github.Client
	locks   map[string]chan struct{} // one per slot key, never freed
	pending map[string]*job          // the queued, not yet started job of a slot key

	evMu      sync.Mutex // one event or Reassign at a time; taken before forkMu
	commentMu sync.Mutex
	limitMu   sync.Mutex                           // MaxLive enforcement
	forkMu    sync.Mutex                           // fork preview approval state, see Approve
	runCtx    context.Context                      // Start's context, under mu
	stopped   bool                                 // Start's loop ended: no build starts, under mu
	wg        sync.WaitGroup                       // builds; Add only under mu while !stopped
	after     func(time.Duration) <-chan time.Time // Poll's waits; time.After when nil (tests set a fake clock)
	retryIn   time.Duration                        // first webhook retry; firstRetry when 0 (tests shorten it)
}

// item is an event on its way to Start's loop. done (buffered), if set, gets
// Handle's error: the sender retries. Otherwise the loop does, counting tries.
type item struct {
	ev    github.Event
	tries int
	done  chan error
}

// job is one push's prepared deploys (one service in production, every
// service of a preview) waiting for their slot (and a build slot, for
// previews). key is the service ID for production, the preview ID for a
// preview.
type job struct {
	key, sha string
	deps     []store.Deploy
	p        store.Project
	preview  bool
	check    int64         // the preview build's check run, 0 if creating it failed
	cancel   chan struct{} // closed when a newer push supersedes the job
	by       string        // the superseding SHA, set under Controller.mu before cancel closes
}

func (c *Controller) init() {
	c.initOnce.Do(func() {
		c.queue = make(chan item, queueSize)
		n := c.MaxBuilds
		if n <= 0 {
			n = 2
		}
		c.slots = make(chan struct{}, n)
		c.locks = map[string]chan struct{}{}
		c.pending = map[string]*job{}
	})
}

// Enqueue queues ev for Start's loop; false when the queue (256) is full.
func (c *Controller) Enqueue(ev github.Event) bool { return c.enqueue(item{ev: ev}) }

func (c *Controller) enqueue(it item) bool {
	c.init()
	select {
	case c.queue <- it:
		return true
	default:
		return false
	}
}

// Start binds builds to ctx (Approve's included) and handles queued events
// until ctx ends; then no build starts, and the returned channel closes once
// every build has finished. Events are handled one at a time, in order, so
// two pushes to one branch are never reordered; each build runs in its own
// goroutine.
// ponytail: one event loop, so a slow GitHub answer delays later events; a
// worker per repo if that ever matters.
func (c *Controller) Start(ctx context.Context) <-chan struct{} {
	c.init()
	c.mu.Lock()
	c.runCtx = ctx
	c.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.loop(ctx)
		c.mu.Lock()
		c.stopped = true
		c.mu.Unlock()
		c.wg.Wait()
	}()
	return done
}

func (c *Controller) loop(ctx context.Context) {
	idle := time.NewTicker(idleEvery)
	defer idle.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-idle.C:
			c.stopIdle(ctx)
		case it := <-c.queue:
			c.process(ctx, it)
		}
	}
}

// process handles it. A webhook event that failed for a reason that passes is
// queued again later: GitHub never redelivers on its own, and a reconcile
// cannot see a PR that opened and closed between two listings. Events can so
// be handled late or out of order; Handle checks each against GitHub.
// ponytail: pending retries are in memory and lost when hanrel stops; the
// startup reconcile finds most of them again.
func (c *Controller) process(ctx context.Context, it item) {
	ev := it.ev
	err := c.Handle(ctx, ev)
	if err != nil {
		slog.Warn("github event", "kind", ev.Kind, "delivery", ev.Delivery, "repo", ev.Repo, "try", it.tries+1, "err", err)
	}
	if it.done != nil {
		it.done <- err
		return
	}
	if !passing(err) || it.tries >= maxRetries {
		return
	}
	wait := max(cmp.Or(c.retryIn, firstRetry)<<it.tries, github.RetryAfter(err))
	it.tries++
	time.AfterFunc(wait, func() {
		if ctx.Err() == nil && !c.enqueue(it) {
			slog.Warn("github event dropped: queue full on retry", "kind", ev.Kind, "delivery", ev.Delivery, "repo", ev.Repo)
		}
	})
}

// passing reports whether err may go away by itself: GitHub down, slow or
// rate limiting, hanrel stopping, or an audit entry that could not be written
// (nothing deploys without it). A refusal (403, 404, a name with no
// preview label) is not.
func passing(err error) bool {
	return errors.Is(err, github.ErrTemporary) || errors.Is(err, github.ErrRateLimited) ||
		errors.Is(err, context.Canceled) || errors.Is(err, errStopped) || errors.Is(err, store.ErrAudit)
}

// Handle acts on one event. Builds it starts run in the background under ctx.
func (c *Controller) Handle(ctx context.Context, ev github.Event) error {
	c.init()
	c.evMu.Lock()
	defer c.evMu.Unlock()
	if !ev.RepoScoped() {
		// Installation events act only on an installation bound to a team.
		team, err := c.Store.InstallationTeam(ev.InstallationID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		} else if err != nil {
			return err
		}
		return c.installation(ctx, team, ev)
	}
	// The receiver checked this already; Handle checks again for events that
	// come from elsewhere (reconcile). A repo whose installation is unbound,
	// bound to another team or suspended is ignored.
	ok, err := c.Store.RefreshRepoInstallation(ev.RepoID, ev.InstallationID, ev.Repo)
	if err != nil || !ok {
		return err
	}
	p, err := c.Store.ProjectByRepo(ev.RepoID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil || p.Deleting {
		return err
	}
	switch ev.Kind {
	case github.EventPush:
		return c.push(ctx, p, ev)
	case github.EventPROpen:
		return c.prOpen(ctx, p, ev)
	case github.EventPRClosed:
		return c.prClosed(ctx, p, ev)
	case github.EventBranchDeleted:
		return c.branchDeleted(ctx, p, ev)
	case github.EventApprove:
		return c.approveEvent(ctx, p, ev)
	case github.EventRerun:
		return c.rerun(ctx, p, ev)
	}
	return nil
}

// Token is Deployer.Tokens: a contents:read token for p's repo, minted from
// the installation stored on the project (never one named by an event). Its
// errors never contain a token.
func (c *Controller) Token(ctx context.Context, p store.Project) (string, error) {
	if off, err := c.Store.InstallationSuspended(p.InstallationID); err != nil || off {
		return "", errors.Join(errors.New("installation token: installation suspended or unbound"), err)
	}
	gh, err := c.client()
	if err != nil {
		return "", err
	}
	tok, err := gh.InstallationToken(ctx, p.InstallationID, p.GitHubRepoID, map[string]string{"contents": "read"})
	if err != nil {
		return "", fmt.Errorf("installation token: %w", err)
	}
	return tok.Value, nil
}

// client returns the App client, loading the stored App on first use.
func (c *Controller) client() (*github.Client, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gh != nil {
		return c.gh, nil
	}
	if c.GitHub == nil {
		return nil, errors.New("GitHub is not configured")
	}
	if c.GitHub.App.ID != 0 {
		c.gh = c.GitHub
		return c.gh, nil
	}
	app, _, _, err := c.Store.GitHubApp(c.Deployer.Key)
	if err != nil {
		return nil, fmt.Errorf("github app: %w", err)
	}
	c.gh = &github.Client{BaseURL: c.GitHub.BaseURL, HTTP: c.GitHub.HTTP, WriteGap: c.GitHub.WriteGap, App: app}
	return c.gh, nil
}

func repoOf(p store.Project) github.Repo {
	owner, name, _ := strings.Cut(p.GitHubRepo, "/")
	return github.Repo{ID: p.GitHubRepoID, Owner: owner, Name: name, Installation: p.InstallationID}
}

// headOf returns the head of ev's branch, and whether ev's SHA is still its branch's head on GitHub, so
// an old signed delivery replayed inside the dedupe window cannot redeploy
// an old commit.
func headOf(ctx context.Context, gh *github.Client, p store.Project, ev github.Event) (head github.Head, ok bool, err error) {
	head, err = gh.BranchHead(ctx, repoOf(p), ev.Branch)
	if err != nil {
		return head, false, err
	}
	if head.SHA != ev.SHA {
		slog.Info("github push skipped: no longer the branch head", "project", p.Name, "branch", ev.Branch, "sha", ev.SHA, "head", head.SHA)
		return head, false, nil
	}
	return head, true, nil
}

// push deploys the project's branch to production (every service), any other branch as its
// preview. A SHA already deployed (or queued) there is skipped.
func (c *Controller) push(ctx context.Context, p store.Project, ev github.Event) error {
	if !shaRe.MatchString(ev.SHA) {
		return fmt.Errorf("push: commit %q is not a SHA", ev.SHA)
	}
	if err := validate.Ref(ev.Branch); err != nil {
		slog.Info("github push skipped: branch name not allowed", "project", p.Name, "err", err)
		return nil
	}
	gh, err := c.client()
	if err != nil {
		return err
	}
	if ev.Branch == p.Branch {
		return c.pushProduction(ctx, gh, p, ev)
	}

	pv, err := c.Store.PreviewByBranch(p.ID, ev.Branch)
	switch {
	case err == nil && pv.HeadSHA == ev.SHA && pv.State == "closed":
		// Somebody closed it, maybe while it built, which fails the build. A
		// listing that is behind, or a repeated delivery, is no new push. (A
		// deleted branch has no HeadSHA any more.)
		return nil
	case err == nil && pv.HeadSHA == ev.SHA:
		// As for production: only a failed build of this commit is retried.
		deps, err := c.Store.ListSlotDeploys(p.ID, pv.ID)
		if err != nil {
			return err
		}
		if stackStatus(stackOf(deps, ev.SHA)) != "failed" {
			return nil
		}
	case err != nil && !errors.Is(err, store.ErrNotFound):
		return err
	}
	head, ok, err := headOf(ctx, gh, p, ev)
	if !ok {
		return err
	}
	deps, err := c.Deployer.PreparePreview(ctx, p.ID, deploy.PreviewDeploy{Preview: store.Preview{Branch: ev.Branch}, SHA: ev.SHA})
	if err != nil {
		return err
	}
	j := &job{key: deps[0].PreviewID, sha: ev.SHA, deps: deps, p: p, preview: true}
	if pv, err = c.Store.GetPreview(p.TeamID, p.ID, j.key); err != nil {
		c.abandon(j, err)
		return err
	}
	if err := c.auditDeploys(p, ev, head.Author, "previews:deploy", " preview="+pv.Label, deps); err != nil {
		return err
	}
	j.check, err = gh.CreateCheckRun(ctx, repoOf(p), github.CheckRun{Name: checkName(p), HeadSHA: ev.SHA, Status: "in_progress", Title: "Building preview", Summary: "Building " + ev.SHA + "."})
	if err != nil {
		slog.Warn("github check run", "project", p.Name, "branch", ev.Branch, "err", err) // build anyway
	}
	pv.HeadSHA, pv.CheckRunID, pv.LastPushAt = ev.SHA, j.check, time.Now()
	if err := c.Store.UpdatePreview(pv); err != nil {
		c.abandon(j, err)
		return err
	}
	return c.start(ctx, j)
}

// pushProduction releases ev's commit: every service of p, as its hanrel.yaml
// declares them, that has not deployed it yet.
func (c *Controller) pushProduction(ctx context.Context, gh *github.Client, p store.Project, ev github.Event) error {
	svcs, err := c.Store.ListServices(p.ID)
	if err != nil {
		return err
	}
	due := func(svc store.Service) (bool, error) { return c.due(p, svc, ev) }
	any := false
	for _, svc := range svcs {
		ok, err := due(svc)
		if err != nil {
			return err
		}
		any = any || ok
	}
	if !any {
		return nil
	}
	head, ok, err := headOf(ctx, gh, p, ev)
	if !ok {
		return err
	}
	rel, err := c.Deployer.PrepareRelease(deploy.WithBy(ctx, deploy.By{Actor: who(ev), IP: fromGitHub}), p.ID, ev.SHA, ev.SHA, due)
	errs := []error{err}
	if len(rel.Deploys) > 0 {
		if err := c.auditDeploys(p, ev, head.Author, "deploys:push", "", rel.Deploys); err != nil {
			return errors.Join(append(errs, err)...)
		}
	}
	for _, dep := range rel.Deploys { // whatever was prepared deploys, even if a later one could not be
		errs = append(errs, c.start(ctx, &job{key: dep.ServiceID, sha: ev.SHA, deps: []store.Deploy{dep}, p: p}))
	}
	return errors.Join(errs...)
}

// due reports whether svc still has to deploy ev's commit to production.
func (c *Controller) due(p store.Project, svc store.Service, ev github.Event) (bool, error) {
	if svc.LeftBlueprint == ev.SHA {
		return false, nil // this commit's hanrel.yaml let go of it: it runs on as it was
	}
	deps, err := c.Store.ListServiceDeploys(svc.ID, "")
	if err != nil {
		return false, err
	}
	if len(deps) > 0 && deps[0].Ref == ev.SHA && deps[0].Status != "failed" {
		return false, nil
	}
	// A listing can be minutes old (webhook mode reconciles every 10
	// minutes), so a polled push of a commit production already ran is one a
	// rollback or a manual deploy has since replaced: never undo it.
	if ev.Polled && slices.ContainsFunc(deps, func(d store.Deploy) bool {
		return d.Status != "failed" && (d.Ref == ev.SHA || d.Commit == ev.SHA)
	}) {
		slog.Info("github polled push skipped: production already deployed this commit", "project", p.Name, "service", svc.Name, "sha", ev.SHA)
		return false, nil
	}
	return true, nil
}

// prOpen records a same repo PR on its branch preview: the PR comment, and
// the check run of its head if that is missing. The build comes from the
// push. A fork PR goes to the approval gate (forkOpen) and never builds here.
func (c *Controller) prOpen(ctx context.Context, p store.Project, ev github.Event) error {
	if ev.Fork {
		return c.forkOpen(ctx, p, ev)
	}
	if ev.HeadRef == p.Branch {
		return nil // the production branch has no preview
	}
	if ev.PR <= 0 || validate.Ref(ev.HeadRef) != nil {
		slog.Info("github PR skipped: bad number or branch name not allowed", "project", p.Name, "pr", ev.PR)
		return nil
	}
	gh, err := c.client()
	if err != nil {
		return err
	}
	// A late or replayed event must not mark a closed PR open again: its
	// branch preview would then outlive the branch's other PRs.
	pull, err := gh.Pull(ctx, repoOf(p), ev.PR)
	if err != nil && !errors.Is(err, github.ErrNotFound) {
		return err
	}
	if err == nil && pull.State != "open" {
		slog.Info("github PR open skipped: the pull request is closed", "project", p.Name, "pr", ev.PR)
		return nil
	}
	label, err := deploy.PreviewLabel(p.Name, ev.HeadRef)
	if err != nil {
		slog.Info("github PR skipped: no preview label", "project", p.Name, "pr", ev.PR, "err", err)
		return nil
	}
	pv, err := c.Store.EnsurePreview(store.Preview{ProjectID: p.ID, Branch: ev.HeadRef, Label: label})
	if err != nil {
		return err
	}
	if _, err := c.Store.OpenPreviewPR(pv.ID, ev.PR); err != nil {
		return err
	}
	if pv.HeadSHA == ev.SHA && pv.CheckRunID == 0 {
		if err := c.ensureCheck(ctx, gh, p, pv); err != nil {
			slog.Warn("github check run", "project", p.Name, "pr", ev.PR, "err", err)
		}
	}
	return c.comment(ctx, gh, p, pv.ID, ev.PR)
}

// ensureCheck creates the missing check run of pv's head from its newest
// deploys' state.
func (c *Controller) ensureCheck(ctx context.Context, gh *github.Client, p store.Project, pv store.Preview) error {
	deps, err := c.Store.ListSlotDeploys(p.ID, pv.ID)
	if err != nil {
		return err
	}
	stack := stackOf(deps, pv.HeadSHA)
	if len(stack) == 0 {
		return nil
	}
	cr := github.CheckRun{Name: checkName(p), HeadSHA: pv.HeadSHA, Status: "in_progress", Title: "Building preview", Summary: "Building " + pv.HeadSHA + "."}
	if st := stackStatus(stack); st == "live" || st == "failed" {
		cr = c.checkRun(p, pv, stack)
	}
	if pv.CheckRunID, err = gh.CreateCheckRun(ctx, repoOf(p), cr); err != nil {
		return err
	}
	return c.Store.UpdatePreview(pv)
}

// errStopped refuses a build once Start's context has ended.
var errStopped = errors.New("hanrel is shutting down")

// start queues j. A queued (not yet started) job of the same slot is
// superseded by it; a running one is not. Once ctx or Start's context has
// ended it drops j and returns errStopped.
func (c *Controller) start(ctx context.Context, j *job) error {
	j.cancel = make(chan struct{})
	c.mu.Lock()
	if c.stopped || ctx.Err() != nil {
		c.mu.Unlock()
		c.drop(ctx, j)
		return errStopped
	}
	c.supersede(j.key, j.sha)
	c.pending[j.key] = j
	lock := c.locks[j.key]
	if lock == nil {
		lock = make(chan struct{}, 1)
		c.locks[j.key] = lock
	}
	c.wg.Go(func() { c.run(ctx, j, lock) }) // under mu: never after Start's wg.Wait began
	c.mu.Unlock()
	return nil
}

// supersede cancels the queued job of key, if any, in favour of commit by.
// c.mu must be held.
func (c *Controller) supersede(key, by string) {
	if old := c.pending[key]; old != nil {
		old.by = by
		close(old.cancel)
		delete(c.pending, key)
	}
}

// acquire takes one place in sem, unless j is superseded or ctx ends first.
func acquire(ctx context.Context, j *job, sem chan struct{}) bool {
	select {
	case sem <- struct{}{}:
		return true
	case <-j.cancel:
	case <-ctx.Done():
	}
	return false
}

// run waits for j's slot (one deploy per production or preview at a time),
// then for a preview a build slot, then deploys. While it waits, a newer
// push to the same slot cancels it.
func (c *Controller) run(ctx context.Context, j *job, lock chan struct{}) {
	if !acquire(ctx, j, lock) {
		c.drop(ctx, j)
		return
	}
	defer func() { <-lock }()
	if j.preview {
		if !acquire(ctx, j, c.slots) {
			c.drop(ctx, j)
			return
		}
		defer func() { <-c.slots }()
	}
	c.mu.Lock()
	superseded := j.by != ""
	if !superseded {
		delete(c.pending, j.key) // started: no longer cancellable
	}
	c.mu.Unlock()
	if superseded {
		c.drop(ctx, j)
		return
	}
	deps := c.execute(ctx, j)
	if !j.preview {
		return
	}
	c.Settle(ctx, j.p, deps)
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reportWithin)
	defer cancel()
	c.report(rctx, j, deps)
}

// Settle ends a push to a preview of p, whose deploys deps are: services the
// preview no longer has stop, and so does the project's oldest preview over the
// limit.
func (c *Controller) Settle(ctx context.Context, p store.Project, deps []store.Deploy) {
	if err := c.Deployer.SettlePreview(ctx, deps); err != nil {
		slog.Warn("stop services a preview no longer has", "project", p.Name, "err", err)
	}
	if slices.ContainsFunc(deps, func(d store.Deploy) bool { return d.Status == "live" }) {
		if err := c.limit(ctx, p); err != nil {
			slog.Warn("live preview limit", "project", p.Name, "err", err)
		}
	}
}

// execute runs j's deploys side by side and returns how each ended.
// ponytail: MaxBuilds counts previews, not services: a preview of ten
// services builds ten images at once, in one builder (2 CPUs, 2 GiB): its
// project's, or for a fork the push's throwaway one.
func (c *Controller) execute(ctx context.Context, j *job) []store.Deploy {
	out := make([]store.Deploy, len(j.deps))
	var wg sync.WaitGroup
	for i, dep := range j.deps {
		wg.Go(func() {
			var err error
			if out[i], err = c.Deployer.Execute(ctx, dep); err != nil {
				slog.Warn("github deploy failed", "project", j.p.Name, "deploy", dep.ID, "err", err)
			}
		})
	}
	wg.Wait()
	return out
}

// stackOf returns the newest deploy of commit sha of each service in deps (one
// preview's deploys, newest first).
func stackOf(deps []store.Deploy, sha string) []store.Deploy {
	var out []store.Deploy
	for _, d := range deps {
		if d.Commit == sha && !slices.ContainsFunc(out, func(x store.Deploy) bool { return x.ServiceID == d.ServiceID }) {
			out = append(out, d)
		}
	}
	slices.Reverse(out) // the order they were prepared in, the primary first
	return out
}

// stackStatus is "failed" if any deploy of a stack failed, "live" if all are
// live, "" for no deploys, and "building" or "superseded" otherwise.
func stackStatus(stack []store.Deploy) string {
	status := ""
	for _, d := range stack {
		switch {
		case d.Status == "failed":
			return "failed"
		case d.Status == "building" || d.Status == "starting":
			status = "building"
		case status != "building" && d.Status != "live":
			status = d.Status
		case status == "":
			status = d.Status
		}
	}
	return status
}

// drop records a job that never started as failed: superseded by a newer
// push, or cut off by shutdown. Its check run is cancelled.
func (c *Controller) drop(ctx context.Context, j *job) {
	c.mu.Lock()
	by := j.by
	if c.pending[j.key] == j {
		delete(c.pending, j.key)
	}
	c.mu.Unlock()
	reason := "superseded by " + by
	if by == "" {
		reason = "cancelled: hanrel is shutting down"
	}
	c.abandon(j, errors.New(reason))
	if !j.preview || j.check == 0 {
		return
	}
	gh, err := c.client()
	if err != nil {
		return
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reportWithin)
	defer cancel()
	cr := github.CheckRun{ID: j.check, Status: "completed", Conclusion: "cancelled", Title: "Superseded", Summary: "This build was " + reason + " before it started.\n"}
	if by == "" {
		cr.Title = "Cancelled"
	}
	if err := gh.UpdateCheckRun(rctx, repoOf(j.p), cr); err != nil {
		slog.Warn("github check run", "project", j.p.Name, "sha", j.sha, "err", err)
	}
}

// abandon marks j's deploys failed with err, which never holds a secret.
func (c *Controller) abandon(j *job, err error) {
	for _, dep := range j.deps {
		dep.Status, dep.Error = "failed", err.Error()
		if uerr := c.Store.UpdateDeploy(dep); uerr != nil {
			slog.Warn("record dropped deploy", "deploy", dep.ID, "err", uerr)
		}
	}
}
