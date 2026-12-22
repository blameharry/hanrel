package ghsync

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"unicode"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/github"
	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
)

const (
	logLines   = 50       // build log lines in a failed check run
	logTail    = 64 << 10 // bytes read from the end of a build log
	maxSummary = 60000    // GitHub caps a check run summary at 65535
)

// mdEscape makes attacker controlled text (branch names, PR titles, fork
// owners) inert in GitHub Markdown: every character that starts a link,
// image, emphasis, code, heading, table, HTML or mention is backslash
// escaped, and control characters (newlines included) are dropped.
func mdEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case unicode.IsControl(r):
		case strings.ContainsRune("\\`*_[]<>()#|!@", r):
			b.WriteByte('\\')
			b.WriteRune(r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// fence puts text in a code block whose fence is longer than any backtick run
// in it, so the text cannot close the block. Control characters other than
// newline and tab are dropped.
func fence(text string) string {
	text = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, strings.ToValidUTF8(text, "?"))
	longest, run := 0, 0
	for _, r := range text {
		if r == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	f := strings.Repeat("`", max(3, longest+1))
	return f + "\n" + strings.TrimRight(text, "\n") + "\n" + f + "\n"
}

func checkName(p store.Project) string { return "hanrel / " + p.Name }

func (c *Controller) url(label string) string {
	return "https://" + deploy.PreviewHost(label, c.PreviewDomain)
}

// checkRun is the completed check run of a finished preview deploy.
func (c *Controller) checkRun(p store.Project, pv store.Preview, dep store.Deploy) github.CheckRun {
	cr := github.CheckRun{Name: checkName(p), HeadSHA: dep.Commit, Status: "completed"}
	if dep.Status == "live" {
		cr.Conclusion, cr.DetailsURL, cr.Title = "success", c.url(pv.Label), "Preview ready"
		cr.Summary = "Branch URL: " + c.url(pv.Label) + "\n\nThis push: " + c.pushURL(p, dep) + "\n"
		return cr
	}
	cr.Conclusion, cr.Title = "failure", "Preview failed"
	cr.Summary = c.failureSummary(dep)
	return cr
}

func (c *Controller) pushURL(p store.Project, dep store.Deploy) string {
	l, err := deploy.DeployLabel(p.Name, dep.ID)
	if err != nil {
		return "(none)"
	}
	return c.url(l)
}

// failureSummary is dep's error and the last 50 lines of its build log, both
// redacted again with dep's own secret values (preview snapshot only, see
// deploy.SecretValues) and fenced.
func (c *Controller) failureSummary(dep store.Deploy) string {
	vals, err := c.Deployer.SecretValues(dep)
	if err != nil {
		return "The build failed; its log could not be redacted, so it is not shown here. Read it with hanrel logs " + dep.ID + " --build.\n"
	}
	tail := lastLines(deploy.BuildLogPath(c.Deployer.DataDir, dep.ID), logLines)
	s := "Error:\n" + fence(redact(dep.Error, vals)) + "\nLast build log lines:\n" + fence(redact(tail, vals))
	if len(s) > maxSummary {
		s = strings.ToValidUTF8(s[:maxSummary], "") + "\n(truncated)\n"
	}
	return s
}

func redact(s string, vals [][]byte) string {
	var b strings.Builder
	w := secrets.Redactor(&b, vals)
	_, _ = io.WriteString(w, s) // writes to a strings.Builder never fail
	_ = w.Close()
	return b.String()
}

// lastLines returns the last n lines of the file's last 64 KiB.
func lastLines(path string, n int) string {
	f, err := os.Open(path) //nolint:gosec // DataDir plus a store generated deploy ID
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }() // read only
	if fi, err := f.Stat(); err == nil && fi.Size() > logTail {
		if _, err := f.Seek(-logTail, io.SeekEnd); err != nil {
			return ""
		}
	}
	b, err := io.ReadAll(io.LimitReader(f, logTail))
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}

// commentBody is the one PR comment of (PR, project): branch URL, the newest
// push's URL, its commit and status. Only escaped text reaches Markdown;
// hosts come from the label functions.
func (c *Controller) commentBody(p store.Project, pv store.Preview) string {
	status, push, commit := "Waiting for a push to build", "(none yet)", "(none yet)"
	deps, err := c.Store.ListSlotDeploys(p.ID, pv.ID)
	if err == nil && len(deps) > 0 {
		d := deps[0]
		commit, push = d.Commit, c.pushURL(p, d)
		switch d.Status {
		case "live":
			status = "Ready"
		case "failed":
			status, push = "Failed (see the hanrel check run)", "(build failed)"
		default:
			status = "Building"
		}
	}
	return fmt.Sprintf("**hanrel preview** of %s, branch %s\n\n- Status: %s\n- Branch URL: %s\n- This push: %s\n- Commit: %s\n",
		mdEscape(p.Name), mdEscape(pv.Branch), status, c.url(pv.Label), push, mdEscape(commit))
}

// comment creates the PR comment of pv (pr != 0) or edits the existing one,
// from the store's current state. Comment writes are serialized, so the last
// write always reflects the newest state.
func (c *Controller) comment(ctx context.Context, gh *github.Client, p store.Project, previewID string, pr int) error {
	c.commentMu.Lock()
	defer c.commentMu.Unlock()
	pv, err := c.Store.GetPreview(p.TeamID, p.ID, previewID)
	if err != nil {
		return err
	}
	body := c.commentBody(p, pv)
	if pv.CommentID != 0 {
		return gh.UpdateComment(ctx, repoOf(p), pv.CommentID, body)
	}
	if pr == 0 {
		return nil // no PR yet: pr_open creates the comment
	}
	id, err := gh.CreateComment(ctx, repoOf(p), pr, body)
	if err != nil {
		return err
	}
	pv.CommentID = id
	return c.Store.UpdatePreview(pv)
}

// report completes j's check run and refreshes the PR comment.
func (c *Controller) report(ctx context.Context, j *job, dep store.Deploy) {
	gh, err := c.client()
	if err != nil {
		slog.Warn("github report", "deploy", dep.ID, "err", err)
		return
	}
	pv, err := c.Store.GetPreview(j.p.TeamID, j.p.ID, dep.PreviewID)
	if err != nil {
		slog.Warn("github report", "deploy", dep.ID, "err", err)
		return
	}
	if j.check != 0 {
		cr := c.checkRun(j.p, pv, dep)
		cr.ID = j.check
		if err := gh.UpdateCheckRun(ctx, repoOf(j.p), cr); err != nil {
			slog.Warn("github check run", "deploy", dep.ID, "err", err)
		}
	}
	if err := c.comment(ctx, gh, j.p, pv.ID, 0); err != nil {
		slog.Warn("github comment", "deploy", dep.ID, "err", err)
	}
}
