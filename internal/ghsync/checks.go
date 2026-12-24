package ghsync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strconv"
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
	maxError   = 4000     // bytes of a deploy error in a check run
)

// mdEscape makes attacker controlled text (branch names, PR titles, fork
// owners) inert in GitHub Markdown by putting it in one inline code span:
// inside it GitHub renders no links, autolinks (www., http://, emails),
// mentions, issue refs, entities, emphasis or HTML. The fence is one backtick
// longer than any backtick run in the text, and a space pads each side when
// the text starts or ends with a backtick or both ends are spaces (CommonMark
// strips that padding), so the text can neither close the span nor merge with
// the fence. Control characters and line or paragraph separators are dropped,
// so the span stays on one line.
func mdEscape(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, "?"))
	switch {
	case strings.Trim(s, " ") == "":
		s = strings.Repeat(" ", max(1, len(s))) // CommonMark keeps an all space span as is
	case s[0] == '`' || s[len(s)-1] == '`' || (s[0] == ' ' && s[len(s)-1] == ' '):
		s = " " + s + " " // CommonMark strips exactly this padding
	}
	longest, run := 0, 0
	for _, r := range s {
		if r == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	f := strings.Repeat("`", longest+1)
	return f + s + f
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

// member is one service's deploy in a preview, with its URLs ("" for a service
// without a public host).
type member struct {
	name, branch, push string
	dep                store.Deploy
}

func (c *Controller) members(p store.Project, pv store.Preview, stack []store.Deploy) []member {
	var out []member
	for _, d := range stack {
		m := member{name: d.ServiceID, dep: d}
		if svc, err := c.Store.DeployService(d); err == nil { // else deleted meanwhile
			m.name = svc.Name
			if store.Public(svc.Type) {
				if l, err := deploy.BranchLabel(p, svc, pv); err == nil {
					m.branch = c.url(l)
				}
				if l, err := deploy.DeployLabel(deploy.ServiceLabel(p, svc), d.ID); err == nil {
					m.push = c.url(l)
				}
			}
		}
		out = append(out, m)
	}
	return out
}

// checkRun is the completed check run of a finished preview: a success only
// if every service is live.
func (c *Controller) checkRun(p store.Project, pv store.Preview, stack []store.Deploy) github.CheckRun {
	cr := github.CheckRun{Name: checkName(p), HeadSHA: stack[0].Commit, Status: "completed"}
	ms := c.members(p, pv, stack)
	var parts []string
	if stackStatus(stack) == "live" {
		cr.Conclusion, cr.DetailsURL, cr.Title = "success", c.url(pv.Label), "Preview ready"
		if i := slices.IndexFunc(ms, func(m member) bool { return m.branch != "" }); i >= 0 && !slices.ContainsFunc(ms, func(m member) bool { return m.branch == cr.DetailsURL }) {
			cr.DetailsURL = ms[i].branch // the branch's file has no main service
		}
		for _, m := range ms {
			part := "Branch URL: " + m.branch + "\n\nThis push: " + m.push + "\n"
			if m.branch == "" {
				part = "Running, no public URL.\n"
			}
			if len(ms) > 1 {
				part = "**" + m.name + "**\n\n" + part // the name is a DNS label: nothing to escape
			}
			parts = append(parts, part)
		}
		cr.Summary = strings.Join(parts, "\n")
		return cr
	}
	cr.Conclusion, cr.Title = "failure", "Preview failed"
	failed := slices.DeleteFunc(ms, func(m member) bool { return m.dep.Status != "failed" })
	for _, m := range failed {
		part := c.failureSummary(m.dep, pv.Fork && hasSecrets(m.dep), maxSummary/len(failed)-100)
		if len(stack) > 1 {
			part = "**" + m.name + "** failed.\n\n" + part
		}
		parts = append(parts, part)
	}
	cr.Summary = strings.Join(parts, "\n")
	return cr
}

// hasSecrets reports whether dep ran with a value that is not public: more than
// its own addresses and what its repo says.
func hasSecrets(dep store.Deploy) bool {
	for k := range dep.Env {
		if !slices.Contains(dep.PlainEnv, k) {
			return true
		}
	}
	return false
}

// failureSummary is dep's error and the last 50 lines of its build log, both
// redacted again with dep's own secret values (preview snapshot only, see
// deploy.SecretValues) and fenced. noLog leaves the log out: a fork build
// that had env could print a value transformed past the redactor, and its
// check run is public. Build log lines are dropped to stay within limit bytes.
//
// A deploy that failed after its build gets its error only, a sentence of
// hanrel's own. What the app or its seed command printed is not for GitHub,
// where anyone may read it: it can hold data no redactor knows.
func (c *Controller) failureSummary(dep store.Deploy, noLog bool, limit int) string {
	vals, err := c.Deployer.SecretValues(dep)
	if err != nil {
		return "The build failed; its log could not be redacted, so it is not shown here. Read it with hanrel logs " + dep.ID + " --build.\n"
	}
	if x, gerr := c.Store.GetDeploy(dep.ID); err == nil && (gerr != nil || x.BuiltAt != nil) {
		where := "Read what the app printed with `hanrel logs " + dep.ID + "`"
		if p, err := c.Store.ProjectByID(dep.ProjectID); err == nil && c.DashboardURL != "" {
			where += " or [in hanrel](" + c.DashboardURL + "/projects/" + p.Name + "/deploys/" + dep.ID + ")"
		}
		return "Built, but it did not start:\n" + fence(redact(clip(dep.Error, maxError), vals)) + "\n" + where + ".\n"
	}
	if noLog {
		return "Error:\n" + fence(redact(clip(dep.Error, maxError), vals)) + "\nThis fork build had the preview env, so its log is not shown here. Read it with hanrel logs " + dep.ID + " --build.\n"
	}
	tail := lastLines(deploy.BuildLogPath(c.Deployer.DataDir, dep.ID), logLines)
	head := "Error:\n" + fence(redact(clip(dep.Error, maxError), vals)) + "\nLast build log lines:\n"
	// Keep the newest log lines: trim the tail from its front, at a line
	// start, before fencing, so the fence always closes.
	tail = redact(tail, vals)
	if budget := max(0, limit-len(head)-100); len(tail) > budget {
		tail = tail[len(tail)-budget:]
		if i := strings.IndexByte(tail, '\n'); i >= 0 {
			tail = tail[i+1:]
		}
		tail = strings.ToValidUTF8(tail, "")
	}
	s := head + fence(tail)
	return s
}

// clip keeps the first n bytes of s.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + " (truncated)"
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

// commentBody is the one PR comment of (PR, project): the newest push's commit
// and status, and each service's branch and per push URL. Only escaped text reaches Markdown;
// hosts come from the label functions.
func (c *Controller) commentBody(p store.Project, pv store.Preview) string {
	const failed = "Failed (see the hanrel check run)"
	status, commit := "Waiting for a push to build", "(none yet)"
	lines := "- Branch URL: " + c.url(pv.Label) + "\n- This push: (none yet)\n"
	deps, err := c.Store.ListSlotDeploys(p.ID, pv.ID)
	if err == nil && len(deps) > 0 {
		commit, lines = deps[0].Commit, ""
		stack := stackOf(deps, commit)
		state := func(st string) string {
			switch st {
			case "live":
				return "Ready"
			case "failed":
				return failed
			}
			return "Building"
		}
		status = state(stackStatus(stack))
		ms := c.members(p, pv, stack)
		for _, m := range ms {
			st, push := state(m.dep.Status), m.push
			if st == failed {
				push = "(build failed)"
			}
			switch {
			case len(ms) == 1:
				lines = "- Branch URL: " + c.url(pv.Label) + "\n- This push: " + push + "\n"
			case m.branch == "":
				lines += "- " + m.name + ": " + st + "\n" // the name is a DNS label: nothing to escape
			default:
				lines += "- " + m.name + ": " + st + ", " + m.branch + " (this push: " + push + ")\n"
			}
		}
	}
	switch pv.State {
	case "stopped":
		status = "Stopped (idle or over the live preview limit); a push rebuilds it"
	case "closed":
		status = "Removed; a push rebuilds it"
	}
	if pv.Fork && pv.ApprovedSHA != pv.HeadSHA {
		status = "Waiting for a maintainer to approve " + mdEscape(pv.HeadSHA) + " (hanrel previews approve " + p.Name + " " + strconv.Itoa(pv.PR) + ")"
	}
	return fmt.Sprintf("**hanrel preview** of %s, branch %s\n\n- Status: %s\n%s- Commit: %s\n",
		mdEscape(p.Name), mdEscape(pv.Branch), status, lines, mdEscape(commit))
}

// comment creates or edits hanrel's comment on PR pr of the preview, or,
// with pr 0, on every open PR of it. Each PR gets its own comment, created
// once and edited after. Comment writes are serialized and the body is read
// from the store under the lock, so the last write reflects the newest state.
func (c *Controller) comment(ctx context.Context, gh *github.Client, p store.Project, previewID string, pr int) error {
	c.commentMu.Lock()
	defer c.commentMu.Unlock()
	pv, err := c.Store.GetPreview(p.TeamID, p.ID, previewID)
	if err != nil {
		return err
	}
	prs, err := c.Store.PreviewPRs(pv.ID)
	if err != nil {
		return err
	}
	body := c.commentBody(p, pv)
	var errs []error
	for _, x := range prs {
		if (pr != 0 && x.PR != pr) || (pr == 0 && !x.Open) {
			continue
		}
		if x.CommentID != 0 {
			errs = append(errs, gh.UpdateComment(ctx, repoOf(p), x.CommentID, body))
			continue
		}
		id, err := gh.CreateComment(ctx, repoOf(p), x.PR, body)
		if err == nil {
			err = c.Store.SetPreviewPRComment(pv.ID, x.PR, id)
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// report completes j's check run and refreshes the PR comment.
func (c *Controller) report(ctx context.Context, j *job, deps []store.Deploy) {
	gh, err := c.client()
	if err != nil {
		slog.Warn("github report", "project", j.p.Name, "sha", j.sha, "err", err)
		return
	}
	pv, err := c.Store.GetPreview(j.p.TeamID, j.p.ID, j.key)
	if err != nil {
		slog.Warn("github report", "project", j.p.Name, "sha", j.sha, "err", err)
		return
	}
	if j.check != 0 {
		cr := c.checkRun(j.p, pv, deps)
		cr.ID = j.check
		if err := gh.UpdateCheckRun(ctx, repoOf(j.p), cr); err != nil {
			slog.Warn("github check run", "project", j.p.Name, "sha", j.sha, "err", err)
		}
	}
	if err := c.comment(ctx, gh, j.p, pv.ID, 0); err != nil {
		slog.Warn("github comment", "project", j.p.Name, "sha", j.sha, "err", err)
	}
}
