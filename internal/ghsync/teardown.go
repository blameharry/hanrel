package ghsync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/github"
	"github.com/blameharry/hanrel/internal/store"
)

const (
	defaultMaxLive  = 10
	defaultIdleStop = 7 * 24 * time.Hour
	idleEvery       = time.Hour
	removedComment  = "Preview removed (PR closed)."
	goneComment     = "Preview removed (project deleted)."
)

// branchDeleted tears down the branch's preview once GitHub confirms the
// branch is gone (a shifted listing page, or a branch deleted and pushed
// again, must not tear down a live preview; a failed check tears nothing
// down). Its head is forgotten, so the branch pushed again (even at the
// same commit) builds again.
func (c *Controller) branchDeleted(ctx context.Context, p store.Project, ev github.Event) error {
	pv, err := c.Store.PreviewByBranch(p.ID, ev.Branch)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	gh, err := c.client()
	if err != nil {
		return err
	}
	if head, err := gh.BranchHead(ctx, repoOf(p), ev.Branch); err != nil || head.SHA != "" {
		if err == nil {
			slog.Info("github branch delete skipped: the branch exists", "project", p.Name, "branch", ev.Branch)
		}
		return err
	}
	if err := c.teardown(ctx, p, pv, who(ev), "branch deleted"); err != nil {
		return err
	}
	if pv, err = c.Store.PreviewByID(pv.ID); err != nil {
		return err
	}
	pv.HeadSHA = ""
	return c.Store.UpdatePreview(pv)
}

// prClosed, once GitHub confirms the PR is closed, marks it closed on its preview, so builds stop editing its
// comment, and tears the preview down: a fork PR's always, a branch
// preview only once no other PR from the branch is open. The next push to
// the branch rebuilds it.
func (c *Controller) prClosed(ctx context.Context, p store.Project, ev github.Event) error {
	if ev.PR <= 0 {
		return nil
	}
	if ev.Fork {
		// Serialized with Approve, so a closed fork PR is never rebuilt by
		// an approval that read it open.
		c.forkMu.Lock()
		defer c.forkMu.Unlock()
	}
	// A stale close (a replayed delivery, or a listing taken before the PR
	// was reopened) must not tear down an open PR's preview. A fork PR whose
	// head repo is gone counts as closed, as in ParseEvent.
	gh, err := c.client()
	if err != nil {
		return err
	}
	pull, err := gh.Pull(ctx, repoOf(p), ev.PR)
	switch {
	case errors.Is(err, github.ErrNotFound):
	case err != nil:
		return err
	case pull.State == "open" && pull.HeadRepoID != 0:
		slog.Info("github PR close skipped: the pull request is open", "project", p.Name, "pr", ev.PR)
		return nil
	}
	pv, err := c.Store.PreviewByBranch(p.ID, ev.HeadRef)
	if ev.Fork {
		pv, err = c.Store.PreviewByPR(p.ID, ev.PR, true)
	}
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := c.Store.ClosePreviewPR(pv.ID, ev.PR); err != nil {
		return err
	}
	prs, err := c.Store.PreviewPRs(pv.ID)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(prs, func(x store.PreviewPR) bool { return x.Open }) {
		return nil
	}
	if err := c.teardown(ctx, p, pv, who(ev), fmt.Sprintf("pr %d closed", ev.PR)); err != nil {
		return err
	}
	return c.markRemoved(ctx, p, pv.ID, ev.PR, removedComment)
}

// ProjectGone edits hanrel's comment on every open PR of a project being
// deleted, as far as GitHub lets it: that must not hold up the deletion.
func (c *Controller) ProjectGone(ctx context.Context, p store.Project) {
	if ok, err := c.linked(p); err != nil || !ok {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	pvs, err := c.Store.ListPreviews(p.ID)
	if err != nil {
		slog.Warn("tell GitHub a project is gone", "project", p.Name, "err", err)
		return
	}
	for _, pv := range pvs {
		prs, err := c.Store.PreviewPRs(pv.ID)
		for _, x := range prs {
			if err == nil && x.Open {
				err = c.markRemoved(ctx, p, pv.ID, x.PR, goneComment)
			}
		}
		if err != nil {
			slog.Warn("tell GitHub a project is gone", "project", p.Name, "err", err)
			if ctx.Err() != nil {
				return
			}
		}
	}
}

// PreviewClosed updates hanrel's comment on every open PR of a preview somebody
// closed by hand, as far as GitHub lets it.
func (c *Controller) PreviewClosed(ctx context.Context, p store.Project, pv store.Preview) {
	if ok, err := c.linked(p); err != nil || !ok || deploy.IsUploadBranch(pv.Branch) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	gh, err := c.client()
	if err == nil {
		err = c.comment(ctx, gh, p, pv.ID, 0)
	}
	if err != nil {
		slog.Warn("tell GitHub a preview is closed", "project", p.Name, "preview", pv.Label, "err", err)
	}
}

// markRemoved edits hanrel's comment on PR pr, if it has one, to say the
// preview is gone, with text.
func (c *Controller) markRemoved(ctx context.Context, p store.Project, previewID string, pr int, text string) error {
	gh, err := c.client()
	if err != nil {
		return err
	}
	c.commentMu.Lock()
	defer c.commentMu.Unlock()
	prs, err := c.Store.PreviewPRs(previewID)
	if err != nil {
		return err
	}
	for _, x := range prs {
		if x.PR == pr && x.CommentID != 0 {
			return gh.UpdateComment(ctx, repoOf(p), x.CommentID, text)
		}
	}
	return nil
}

// installation handles installation events of an installation bound to a
// team: install_gone and repos_removed tear down every preview of the
// affected projects and unlink them; suspension blocks their events (see
// RefreshRepoInstallation) and token minting until unsuspended.
func (c *Controller) installation(ctx context.Context, team string, ev github.Event) error {
	switch ev.Kind {
	case github.EventInstallSuspended, github.EventInstallUnsuspended:
		on := ev.Kind == github.EventInstallSuspended
		action := map[bool]string{true: "github:suspend", false: "github:unsuspend"}[on]
		return errors.Join(c.Store.SetInstallationSuspended(ev.InstallationID, on),
			c.record(team, who(ev), action, fmt.Sprintf("installation=%d", ev.InstallationID)))
	case github.EventInstallGone, github.EventReposRemoved:
	default:
		return nil
	}
	// Serialized with Approve, which then finds the project unlinked.
	c.forkMu.Lock()
	defer c.forkMu.Unlock()
	ps, err := c.Store.InstallationProjects(ev.InstallationID)
	if err != nil {
		return err
	}
	var errs []error
	for _, p := range ps {
		if ev.Kind == github.EventReposRemoved && !slices.Contains(ev.RepoIDs, p.GitHubRepoID) {
			continue
		}
		// The entries first, and nothing without them: the event is tried
		// again, and then has to find the project and its previews as they are.
		if err := c.recordUnlink(p, who(ev), string(ev.Kind)); err != nil {
			errs = append(errs, err)
			continue
		}
		// Unlinked even if a teardown failed: the state is closed already,
		// so nothing routes it again, and Restore stops what is left.
		errs = append(errs, c.closeAll(ctx, p), c.Store.UnlinkProject(p.ID))
	}
	return errors.Join(errs...)
}

// openPreviews are the previews of p that are not closed yet.
func (c *Controller) openPreviews(p store.Project) ([]store.Preview, error) {
	pvs, err := c.Store.ListPreviews(p.ID)
	return slices.DeleteFunc(pvs, func(pv store.Preview) bool { return pv.State == "closed" }), err
}

// recordUnlink writes the entries of p losing its repo and its previews with
// it: all of them, or none.
func (c *Controller) recordUnlink(p store.Project, actor, reason string) error {
	pvs, err := c.openPreviews(p)
	if err != nil {
		return err
	}
	var es []store.AuditEntry
	for _, pv := range pvs {
		es = append(es, entry(p.TeamID, actor, "previews:teardown", teardownTarget(p, pv, reason)))
	}
	return c.Store.AuditAll(append(es, entry(p.TeamID, actor, "github:unlink", fmt.Sprintf("%s repo=%s reason=%s", p.Name, p.GitHubRepo, reason))))
}

// closeAll tears down every preview of p.
func (c *Controller) closeAll(ctx context.Context, p store.Project) error {
	pvs, err := c.openPreviews(p)
	errs := []error{err}
	for _, pv := range pvs {
		errs = append(errs, c.Deployer.TeardownPreview(ctx, pv.ID))
	}
	return errors.Join(errs...)
}

// Reassign is Store.AssignInstallation (the box owner's call) that also tears
// down the previews of the projects it unlinks, which no event of theirs
// could any more. It runs between events and approvals, so none in progress
// brings a preview back.
func (c *Controller) Reassign(ctx context.Context, id int64, team, account string) (prevTeam string, unlinked int64, err error) {
	c.evMu.Lock()
	defer c.evMu.Unlock()
	c.forkMu.Lock()
	defer c.forkMu.Unlock()
	ps, err := c.Store.InstallationProjects(id)
	if err != nil {
		return "", 0, err
	}
	if prevTeam, unlinked, err = c.Store.AssignInstallation(id, team, account); err != nil {
		return "", 0, err
	}
	for _, p := range ps {
		if p.TeamID == team {
			continue
		}
		// The assignment stands even if a teardown failed: the state is
		// closed already, and Restore stops what is left.
		if err := errors.Join(c.recordUnlink(p, boxOwner, "installation reassigned"), c.closeAll(ctx, p)); err != nil {
			slog.Warn("installation reassigned", "project", p.Name, "err", err)
		}
	}
	return prevTeam, unlinked, nil
}

// limit stops p's live previews beyond MaxLive, the oldest push first. It
// runs after a preview goes live, in that build's goroutine.
// ponytail: one live deploy lookup per preview of the project; a joined
// query if projects ever hold thousands of previews.
// ponytail: a push landing between the scan and the stop has its build fail
// with "preview stopped" (the push reactivated the preview, the stop then
// stopped it again); the next push rebuilds. Only the oldest live preview
// is ever picked, so this needs a push to it at that very moment.
func (c *Controller) limit(ctx context.Context, p store.Project) error {
	n := c.MaxLive
	if n <= 0 {
		n = defaultMaxLive
	}
	c.limitMu.Lock()
	defer c.limitMu.Unlock()
	pvs, err := c.Store.ListPreviews(p.ID) // newest push first
	if err != nil {
		return err
	}
	var errs []error
	for _, pv := range pvs {
		if pv.State != "active" {
			continue
		}
		if _, err := c.Store.LivePreviewDeploy(pv.ID); errors.Is(err, store.ErrNotFound) {
			continue
		} else if err != nil {
			return err
		}
		if n > 0 {
			n--
			continue
		}
		errs = append(errs, c.stop(ctx, p, pv, "live preview limit"))
	}
	return errors.Join(errs...)
}

// stopIdle stops every active preview with no push for IdleStop.
// ponytail: a push landing between the scan and the stop has its build fail
// with "preview stopped"; the next push rebuilds. Hourly scans make it rare.
func (c *Controller) stopIdle(ctx context.Context) {
	idle := c.IdleStop
	if idle <= 0 {
		idle = defaultIdleStop
	}
	ps, err := c.Store.AllProjects()
	if err != nil {
		slog.Warn("idle previews", "err", err)
		return
	}
	for _, p := range ps {
		pvs, err := c.Store.ListPreviews(p.ID)
		if err != nil {
			slog.Warn("idle previews", "project", p.Name, "err", err)
			continue
		}
		for _, pv := range pvs {
			if deploy.IsUploadBranch(pv.Branch) && pv.State != "closed" && time.Since(pv.LastPushAt) > idle {
				// No branch will ever be deleted for it, so its database, disk and
				// images go now. The next upload makes it again.
				err := errors.Join(c.record(p.TeamID, "hanrel", "previews:teardown", fmt.Sprintf("%s preview=%s reason=idle upload", p.Name, pv.Label)), c.Deployer.TeardownPreview(ctx, pv.ID))
				if err != nil {
					slog.Warn("close idle upload preview", "preview", pv.ID, "err", err)
				}
				continue
			}
			if pv.State == "active" && time.Since(pv.LastPushAt) > idle {
				if err := c.stop(ctx, p, pv, "idle"); err != nil {
					slog.Warn("stop idle preview", "preview", pv.ID, "err", err)
				}
			}
		}
	}
}

// teardown tears pv down for actor and audits it.
func (c *Controller) teardown(ctx context.Context, p store.Project, pv store.Preview, actor, reason string) error {
	return errors.Join(c.record(p.TeamID, actor, "previews:teardown", teardownTarget(p, pv, reason)),
		c.Deployer.TeardownPreview(ctx, pv.ID))
}

// stop stops pv for a preview limit and audits it (actor hanrel).
func (c *Controller) stop(ctx context.Context, p store.Project, pv store.Preview, reason string) error {
	return errors.Join(c.record(p.TeamID, "hanrel", "previews:stop", fmt.Sprintf("%s preview=%s reason=%s", p.Name, pv.Label, reason)),
		c.Deployer.StopPreview(ctx, pv.ID))
}

const (
	// fromGitHub stands where an address would: the request came from GitHub's
	// servers, and nobody told hanrel the user's.
	fromGitHub = "github"
	// boxOwner is the actor another team sees, not the owner's token.
	boxOwner = "box owner"
)

func teardownTarget(p store.Project, pv store.Preview, reason string) string {
	return fmt.Sprintf("%s preview=%s reason=%s", p.Name, pv.Label, reason)
}

// record appends one audit entry for what GitHub, the box owner or hanrel on
// its own changed.
func (c *Controller) record(team, actor, action, target string) error {
	return c.Store.Audit(entry(team, actor, action, target))
}

func entry(team, actor, action, target string) store.AuditEntry {
	e := store.AuditEntry{TeamID: team, Actor: actor, Action: action, Target: target}
	if strings.HasPrefix(actor, "github:") {
		e.IP = fromGitHub
	}
	return e
}
