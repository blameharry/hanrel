package ghsync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/github"
	"github.com/blameharry/hanrel/internal/store"
	"github.com/blameharry/hanrel/internal/validate"
)

// Approval refusals callers can tell apart.
var (
	ErrNotHead = errors.New("not the pull request's current head commit")
	ErrNotFork = errors.New("not a fork pull request")
	ErrClosed  = errors.New("the pull request is closed")
	// ErrUnlinked: the project lost its repo link after the caller read it.
	ErrUnlinked = errors.New("the project is no longer linked to its GitHub repo")
)

type ipKey struct{}

// WithIP records the client IP an approval came from, for its audit entry.
func WithIP(ctx context.Context, ip string) context.Context {
	return context.WithValue(ctx, ipKey{}, ip)
}

// gateRun is the action_required check run that asks a maintainer to approve
// sha. lead (Markdown, already escaped) opens the summary.
func gateRun(p store.Project, pr int, sha, lead string) github.CheckRun {
	return github.CheckRun{
		Name: checkName(p), HeadSHA: sha, Status: "completed", Conclusion: "action_required", Title: "Approval needed",
		// Without one GitHub links the App's homepage (the API host); the PR
		// is where a maintainer reviews the commit before approving.
		DetailsURL: "https://github.com/" + p.GitHubRepo + "/pull/" + strconv.Itoa(pr),
		Summary: fmt.Sprintf("%s A maintainer must approve before hanrel builds it. Click \"Approve and build\" or run: hanrel previews approve %s %d\n",
			lead, p.Name, pr),
		Actions: []github.CheckAction{{Label: "Approve and build", Description: "Build this commit as a preview", Identifier: "approve"}},
	}
}

// forkPreview returns the fork preview of PR pr, creating it. It is found by
// PR number, never branch, so a renamed fork branch keeps its one preview.
// The branch is only a note; a name the ref allowlist refuses is stored as
// pr-<n>.
func (c *Controller) forkPreview(p store.Project, pr int, headRef string) (store.Preview, error) {
	pv, err := c.Store.PreviewByPR(p.ID, pr, true)
	if !errors.Is(err, store.ErrNotFound) {
		return pv, err
	}
	branch := headRef
	if validate.Ref(branch) != nil {
		branch = "pr-" + strconv.Itoa(pr)
	}
	label, err := deploy.PRLabel(p.Name, pr)
	if err != nil {
		return store.Preview{}, err
	}
	return c.Store.EnsurePreview(store.Preview{ProjectID: p.ID, Branch: branch, PR: pr, Fork: true, Label: label})
}

// forkHead fetches fork PR pr. A PR that is gone or not from a fork is
// ErrNotFork.
func forkHead(ctx context.Context, gh *github.Client, p store.Project, pr int) (github.Pull, error) {
	pull, err := gh.Pull(ctx, repoOf(p), pr)
	if errors.Is(err, github.ErrNotFound) || (err == nil && (!pull.Fork || pull.HeadRepoID == 0)) {
		return pull, ErrNotFork
	}
	return pull, err
}

// forkOpen handles a fork PR's opened, reopened or synchronize event: the PR
// comment, and for a new head a reset approval and a fresh approval check
// run. Nothing builds until Approve.
func (c *Controller) forkOpen(ctx context.Context, p store.Project, ev github.Event) error {
	if ev.PR <= 0 || !shaRe.MatchString(ev.SHA) {
		slog.Info("github fork PR skipped: bad number or commit", "project", p.Name, "pr", ev.PR)
		return nil
	}
	gh, err := c.client()
	if err != nil {
		return err
	}
	c.forkMu.Lock()
	defer c.forkMu.Unlock()
	// GitHub's head, not ev's, is gated: a replayed older delivery must not
	// reset the approval of a newer head, and a synchronize GitHub has moved
	// past (or a pulls API lagging the webhook) must not leave the head
	// GitHub reports without an approval run.
	// ponytail: a lagging pulls API can still gate an older head than the
	// stored one; that head's build fails the fetched commit check, and the
	// next event or reconcile gates the real head.
	pull, err := forkHead(ctx, gh, p, ev.PR)
	if errors.Is(err, ErrNotFork) || (err == nil && !shaRe.MatchString(pull.HeadSHA)) {
		slog.Info("github fork PR skipped: not a fork PR or no head commit", "project", p.Name, "pr", ev.PR, "sha", ev.SHA)
		return nil
	}
	if err != nil {
		return err
	}
	pv, err := c.forkPreview(p, ev.PR, pull.HeadRef)
	if err != nil {
		return err
	}
	if _, err := c.Store.OpenPreviewPR(pv.ID, ev.PR); err != nil {
		return err
	}
	if pv.HeadSHA != pull.HeadSHA {
		if err := c.gate(ctx, gh, p, &pv, pull.HeadSHA, pull.User); err != nil {
			return err
		}
	}
	return c.comment(ctx, gh, p, pv.ID, ev.PR)
}

// gate makes sha pv's unapproved head: a queued build is cancelled, the
// approval cleared, and an action_required check run asks for approval.
// Callers hold forkMu.
func (c *Controller) gate(ctx context.Context, gh *github.Client, p store.Project, pv *store.Preview, sha, user string) error {
	c.mu.Lock()
	c.supersede(pv.ID, sha)
	c.mu.Unlock()
	id, err := gh.CreateCheckRun(ctx, repoOf(p), gateRun(p, pv.PR, sha, "Fork PR from "+mdEscape(user)+"."))
	if err != nil {
		slog.Warn("github check run", "project", p.Name, "pr", pv.PR, "err", err) // the gate holds; the CLI still approves
	}
	pv.HeadSHA, pv.ApprovedSHA, pv.ApprovedBy, pv.CheckRunID, pv.LastPushAt = sha, "", "", id, time.Now()
	return c.Store.UpdatePreview(*pv)
}

// findFork returns the fork preview whose current check run is ev's run.
// Only the run id ties a click to a PR: two fork PRs can share a head
// commit, and GitHub names no PR on check runs of forks.
func (c *Controller) findFork(p store.Project, ev github.Event) (store.Preview, bool, error) {
	if ev.CheckRunID == 0 {
		return store.Preview{}, false, nil
	}
	pvs, err := c.Store.ListPreviews(p.ID)
	if err != nil {
		return store.Preview{}, false, err
	}
	// ponytail: a scan of the project's previews per click; a check_run_id
	// index if projects ever hold thousands.
	for _, pv := range pvs {
		if pv.Fork && pv.CheckRunID == ev.CheckRunID {
			return pv, true, nil
		}
	}
	return store.Preview{}, false, nil
}

// approveEvent handles a click on "Approve and build". Only a collaborator
// GitHub reports with admin, maintain or write may approve; author
// association and sender are never trusted. The run must be on the PR's
// current head.
func (c *Controller) approveEvent(ctx context.Context, p store.Project, ev github.Event) error {
	by := githubUser(ev.Sender)
	sha := ev.SHA
	if !shaRe.MatchString(sha) {
		sha = "invalid"
	}
	gh, err := c.client()
	if err != nil {
		return err
	}
	perm, err := gh.Permission(ctx, repoOf(p), ev.Sender)
	if err != nil {
		return errors.Join(err, c.audit(ctx, p, ev.PR, sha, by, "permission check failed"))
	}
	if perm != "admin" && perm != "maintain" && perm != "write" {
		pr := ev.PR
		if pv, ok, _ := c.findFork(p, ev); ok {
			pr = pv.PR
		}
		if err := c.audit(ctx, p, pr, sha, by, "needs write access"); err != nil {
			return err
		}
		if pr <= 0 {
			return nil // a replaced run of a fork PR: no PR to name in it
		}
		cr := gateRun(p, pr, sha, "Approval by "+mdEscape(ev.Sender)+" refused: approving needs write access to the repository.")
		cr.ID = ev.CheckRunID
		if err := gh.UpdateCheckRun(ctx, repoOf(p), cr); err != nil {
			slog.Warn("github check run", "project", p.Name, "err", err)
		}
		return nil
	}
	pv, ok, err := c.findFork(p, ev)
	if err != nil {
		return err
	}
	if !ok || sha != pv.HeadSHA {
		return c.audit(ctx, p, ev.PR, sha, by, "not the current approval check run")
	}
	_, err = c.Approve(ctx, p, pv.PR, sha, by)
	if errors.Is(err, ErrNotHead) || errors.Is(err, ErrNotFork) || errors.Is(err, ErrClosed) || errors.Is(err, ErrUnlinked) {
		return nil // audited by Approve
	}
	return err
}

// Approve records approval of exactly sha for fork PR pr and queues its
// build, returning sha. There is no "approve the current head": a human
// approves the commit they reviewed. by is "github:<login>" (button) or
// "token:<token id>" (CLI); the caller has checked by may approve. It fails
// with ErrNotHead if sha is not the PR's current head, ErrNotFork if pr is
// not a fork PR, ErrClosed if it is closed, ErrUnlinked if p lost its link. Every approval and
// refusal is audited. The build fetches refs/pull/<n>/head from the base repo
// and must find sha there, in a throwaway fork builder, with no env unless
// the project opted in.
func (c *Controller) Approve(ctx context.Context, p store.Project, pr int, sha, by string) (string, error) {
	c.init() // the API may approve before any event
	if c.lifetime(ctx).Err() != nil {
		return "", errStopped
	}
	if pr <= 0 {
		return "", fmt.Errorf("%w: pr: must be a positive number", validate.ErrInvalid)
	}
	if !shaRe.MatchString(sha) {
		return "", fmt.Errorf("%w: sha: required, the 40 lowercase hex chars of the reviewed commit", validate.ErrInvalid)
	}
	gh, err := c.client()
	if err != nil {
		return "", err
	}
	// ponytail: one lock for every fork state change, held across GitHub
	// calls, so an approval and a push to the fork never interleave. Per
	// preview locks if fork traffic ever makes this a bottleneck.
	c.forkMu.Lock()
	defer c.forkMu.Unlock()
	// p was read before the lock: an uninstall or a reassignment may have
	// torn its previews down since. Never revive one, nor use an
	// installation that is now another team's.
	repo := p.GitHubRepoID
	if p, err = c.Store.ProjectByID(p.ID); err != nil {
		return "", err
	}
	ok, err := c.mayPoll(p)
	if err != nil {
		return "", err
	}
	if !ok || p.GitHubRepoID != repo {
		return "", errors.Join(ErrUnlinked, c.audit(ctx, p, pr, sha, by, "project not linked"))
	}
	pull, err := forkHead(ctx, gh, p, pr)
	if errors.Is(err, ErrNotFork) {
		return "", errors.Join(err, c.audit(ctx, p, pr, sha, by, "not a fork pull request"))
	}
	if err != nil {
		return "", err
	}
	if pull.State != "open" {
		return "", errors.Join(ErrClosed, c.audit(ctx, p, pr, sha, by, "pull request is closed"))
	}
	if sha != pull.HeadSHA {
		return "", errors.Join(ErrNotHead, c.audit(ctx, p, pr, sha, by, "not the head commit"))
	}
	pv, err := c.forkPreview(p, pr, pull.HeadRef)
	if err != nil {
		return "", err
	}
	if pv.ApprovedSHA == sha && pv.State == "active" {
		deps, err := c.Store.ListSlotDeploys(p.ID, pv.ID)
		if err != nil {
			return "", err
		}
		// A stopped or closed preview's last deploy is no longer running,
		// whatever its status says: approving again rebuilds it.
		if st := stackStatus(stackOf(deps, sha)); st == "building" || st == "live" {
			return sha, nil // approved and building or live already
		}
	}
	deps, err := c.Deployer.PreparePreview(ctx, p.ID, deploy.PreviewDeploy{Preview: pv, SHA: sha, FetchRef: "refs/pull/" + strconv.Itoa(pr) + "/head"})
	if err != nil {
		return "", errors.Join(err, c.audit(ctx, p, pr, sha, by, "the preview could not be prepared"))
	}
	j := &job{key: pv.ID, sha: sha, deps: deps, p: p, preview: true}
	if err := c.auditApproval(ctx, p, pr, sha, by, deployed(deps)); err != nil {
		c.abandon(j, errors.New("audit write failed"))
		return "", err
	}
	j.check, err = gh.CreateCheckRun(ctx, repoOf(p), github.CheckRun{Name: checkName(p), HeadSHA: sha, Status: "in_progress", Title: "Building preview", Summary: "Building " + sha + ", approved by " + mdEscape(by) + "."})
	if err != nil {
		slog.Warn("github check run", "project", p.Name, "pr", pr, "err", err) // build anyway
	}
	pv.HeadSHA, pv.ApprovedSHA, pv.ApprovedBy, pv.CheckRunID, pv.LastPushAt = sha, sha, by, j.check, time.Now()
	if err := c.Store.UpdatePreview(pv); err != nil {
		c.abandon(j, err)
		return "", err
	}
	if _, err := c.Store.OpenPreviewPR(pv.ID, pr); err != nil {
		slog.Warn("github fork PR", "project", p.Name, "pr", pr, "err", err)
	}
	if err := c.start(c.lifetime(ctx), j); err != nil {
		return "", err
	}
	if err := c.comment(ctx, gh, p, pv.ID, pr); err != nil {
		slog.Warn("github comment", "project", p.Name, "pr", pr, "err", err)
	}
	return sha, nil
}

// rerun handles a re-requested check run on an unapproved fork head: it
// asks for approval again. Approved and same repo runs are left alone.
func (c *Controller) rerun(ctx context.Context, p store.Project, ev github.Event) error {
	pv, ok, err := c.findFork(p, ev)
	if err != nil || !ok || pv.HeadSHA != ev.SHA || pv.ApprovedSHA == ev.SHA {
		return err
	}
	gh, err := c.client()
	if err != nil {
		return err
	}
	c.forkMu.Lock()
	defer c.forkMu.Unlock()
	pull, err := forkHead(ctx, gh, p, pv.PR)
	if errors.Is(err, ErrNotFork) || (err == nil && pull.HeadSHA != ev.SHA) {
		return nil
	}
	if err != nil {
		return err
	}
	if pv, err = c.Store.PreviewByPR(p.ID, pv.PR, true); err != nil || pv.ApprovedSHA == ev.SHA {
		return err
	}
	return c.gate(ctx, gh, p, &pv, ev.SHA, pull.User)
}

// audit appends one previews:approve entry for a refusal and why.
func (c *Controller) audit(ctx context.Context, p store.Project, pr int, sha, by, refusal string) error {
	return c.auditApproval(ctx, p, pr, sha, by, " refused: "+refusal)
}

func (c *Controller) auditApproval(ctx context.Context, p store.Project, pr int, sha, by, outcome string) error {
	ip, ok := ctx.Value(ipKey{}).(string)
	if !ok && strings.HasPrefix(by, "github:") {
		ip = fromGitHub
	}
	return c.Store.Audit(store.AuditEntry{TeamID: p.TeamID, Actor: by, Action: "previews:approve", Target: fmt.Sprintf("%s pr=%d sha=%s by=%s%s", p.Name, pr, sha, by, outcome), IP: ip})
}

// lifetime is Start's context, so a build an API approval starts outlives
// the request; before Start (tests only), ctx without its cancellation.
func (c *Controller) lifetime(ctx context.Context) context.Context {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.runCtx != nil {
		return c.runCtx
	}
	return context.WithoutCancel(ctx)
}

// ForkPull returns fork PR pr as GitHub reports it now, for a maintainer to
// review before approving its head. ErrNotFork if it is not a fork PR.
func (c *Controller) ForkPull(ctx context.Context, p store.Project, pr int) (github.Pull, error) {
	if pr <= 0 {
		return github.Pull{}, fmt.Errorf("%w: pr: must be a positive number", validate.ErrInvalid)
	}
	gh, err := c.client()
	if err != nil {
		return github.Pull{}, err
	}
	return forkHead(ctx, gh, p, pr)
}
