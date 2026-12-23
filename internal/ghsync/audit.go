package ghsync

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/blameharry/hanrel/internal/github"
	"github.com/blameharry/hanrel/internal/store"
)

// loginRe is what a GitHub login looks like, an app's ("name[bot]") and an
// enterprise's ("name_company") included.
var loginRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,99}(\[bot\])?$`)

const unknown = "github:unknown"

// who is the audit actor of what ev started. GitHub signs who sent a webhook.
// Polling sees only that something changed.
func who(ev github.Event) string {
	if ev.Polled {
		return unknown
	}
	return githubUser(ev.Sender)
}

// githubUser names a login as an audit actor: anything that is not one is
// unknown, never copied into the log.
func githubUser(login string) string {
	if !loginRe.MatchString(login) {
		return unknown
	}
	return "github:" + login
}

// claimed is what a commit says of its author, for an entry whose actor is
// unknown. Anyone can write any name into a commit, so it is marked as a claim,
// and quoted: no line break, invisible or direction changing character is left.
func claimed(actor, author string) string {
	if actor != unknown || author == "" {
		return ""
	}
	const most = 60
	if r := []rune(author); len(r) > most {
		author = string(r[:most])
	}
	return " claimed_author=" + strconv.QuoteToASCII(author)
}

// deployed lists deploys for an audit target.
func deployed(deps []store.Deploy) string {
	ids := make([]string, len(deps))
	for i, d := range deps {
		ids[i] = d.ID
	}
	return " deploys=" + strings.Join(ids, ",")
}

// auditDeploys records the deploys a push started, before any of them starts:
// without the entry none does.
func (c *Controller) auditDeploys(p store.Project, ev github.Event, author, action, where string, deps []store.Deploy) error {
	actor := who(ev)
	err := c.record(p.TeamID, actor, action, fmt.Sprintf("%s%s branch=%s commit=%s%s%s", p.Name, where, ev.Branch, ev.SHA, deployed(deps), claimed(actor, author)))
	if err != nil {
		c.abandon(&job{deps: deps}, errors.New("audit write failed"))
	}
	return err
}
