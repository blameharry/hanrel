package ghsync

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/blameharry/hanrel/internal/github"
	"github.com/blameharry/hanrel/internal/store"
)

const (
	defaultMaxLive  = 10
	defaultIdleStop = 7 * 24 * time.Hour
	idleEvery       = time.Hour
	removedComment  = "Preview removed (PR closed)."
)

// branchDeleted tears down the branch's preview. Its head is forgotten, so
// the branch pushed again (even at the same commit) builds again.
func (c *Controller) branchDeleted(ctx context.Context, p store.Project, ev github.Event) error {
	pv, err := c.Store.PreviewByBranch(p.ID, ev.Branch)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := c.Deployer.TeardownPreview(ctx, pv.ID); err != nil {
		return err
	}
	if pv, err = c.Store.PreviewByID(pv.ID); err != nil {
		return err
	}
	pv.HeadSHA = ""
	return c.Store.UpdatePreview(pv)
}

// prClosed marks a PR closed on its preview, so builds stop editing its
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
	if err := c.Deployer.TeardownPreview(ctx, pv.ID); err != nil {
		return err
	}
	return c.markRemoved(ctx, p, pv.ID, ev.PR)
}

// markRemoved edits hanrel's comment on PR pr, if it has one, to say the
// preview is gone.
func (c *Controller) markRemoved(ctx context.Context, p store.Project, previewID string, pr int) error {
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
			return gh.UpdateComment(ctx, repoOf(p), x.CommentID, removedComment)
		}
	}
	return nil
}

// installation handles installation events of an installation bound to a
// team: install_gone and repos_removed tear down every preview of the
// affected projects and unlink them; suspension blocks their events (see
// RefreshRepoInstallation) and token minting until unsuspended.
func (c *Controller) installation(ctx context.Context, ev github.Event) error {
	switch ev.Kind {
	case github.EventInstallSuspended, github.EventInstallUnsuspended:
		return c.Store.SetInstallationSuspended(ev.InstallationID, ev.Kind == github.EventInstallSuspended)
	case github.EventInstallGone, github.EventReposRemoved:
	default:
		return nil
	}
	ps, err := c.Store.InstallationProjects(ev.InstallationID)
	if err != nil {
		return err
	}
	var errs []error
	for _, p := range ps {
		if ev.Kind == github.EventReposRemoved && !slices.Contains(ev.RepoIDs, p.GitHubRepoID) {
			continue
		}
		pvs, err := c.Store.ListPreviews(p.ID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, pv := range pvs {
			if pv.State != "closed" {
				errs = append(errs, c.Deployer.TeardownPreview(ctx, pv.ID))
			}
		}
		// Unlinked even if a teardown failed: the state is closed already,
		// so nothing routes it again, and Restore stops what is left.
		errs = append(errs, c.Store.UnlinkProject(p.ID))
		slog.Info("github repo unlinked", "project", p.Name, "event", ev.Kind)
	}
	return errors.Join(errs...)
}

// limit stops p's live previews beyond MaxLive, the oldest push first. It
// runs after a preview goes live.
// ponytail: one live deploy lookup per preview of the project; a joined
// query if projects ever hold thousands of previews.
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
		slog.Info("preview stopped: live preview limit", "project", p.Name, "preview", pv.ID)
		errs = append(errs, c.Deployer.StopPreview(ctx, pv.ID))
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
			if pv.State == "active" && time.Since(pv.LastPushAt) > idle {
				if err := c.Deployer.StopPreview(ctx, pv.ID); err != nil {
					slog.Warn("stop idle preview", "preview", pv.ID, "err", err)
				}
			}
		}
	}
}
