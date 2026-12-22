package github

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// MaxWebhookBody caps a webhook delivery. GitHub caps payloads at 25 MB but
// the events hanrel subscribes to are far smaller.
const MaxWebhookBody = 5 << 20

var ErrSignature = errors.New("webhook signature missing or invalid")

// VerifySignature checks X-Hub-Signature-256 ("sha256=" + lowercase hex of
// HMAC-SHA256(secret, body)) in constant time. A missing header, a SHA-1
// only delivery, an empty secret or any mismatch is ErrSignature.
func VerifySignature(secret, body []byte, header string) error {
	hexSum, ok := strings.CutPrefix(header, "sha256=")
	if !ok || len(secret) == 0 {
		return ErrSignature
	}
	m := hmac.New(sha256.New, secret)
	m.Write(body)
	want := hex.EncodeToString(m.Sum(nil))
	// Compare the hex text, so uppercase hex (which GitHub never sends) fails.
	if !hmac.Equal([]byte(hexSum), []byte(want)) {
		return ErrSignature
	}
	return nil
}

type EventKind string

const (
	EventPush               EventKind = "push"
	EventBranchDeleted      EventKind = "branch_deleted"
	EventPROpen             EventKind = "pr_open"
	EventPRClosed           EventKind = "pr_closed"
	EventApprove            EventKind = "approve"
	EventRerun              EventKind = "rerun"
	EventInstallGone        EventKind = "install_gone"
	EventInstallSuspended   EventKind = "install_suspended"
	EventInstallUnsuspended EventKind = "install_unsuspended"
	EventReposRemoved       EventKind = "repos_removed"
)

// Event is one webhook (or poll) observation, reduced to what hanrel acts on.
type Event struct {
	Kind           EventKind
	Delivery       string
	InstallationID int64
	RepoID         int64
	Repo           string // owner/name
	Branch, SHA    string // push: the branch and head; PR: the base branch and head SHA; check_run: head SHA
	PR             int
	Fork           bool // head repo id != base repo id, or head repo null (treated as closed)
	HeadRef        string
	Sender         string
	CheckRunID     int64
	RepoIDs        []int64 // repos_removed
	// Polled marks an event synthesised by polling or reconcile from a
	// listing, never set from a webhook payload.
	Polled bool
}

// RepoScoped reports whether the event is about one repository (RepoID set).
func (e Event) RepoScoped() bool {
	switch e.Kind {
	case EventPush, EventBranchDeleted, EventPROpen, EventPRClosed, EventApprove, EventRerun:
		return true
	}
	return false
}

type hookRepo struct {
	ID       int64  `json:"id"`
	FullName string `json:"full_name"`
}

type hookPayload struct {
	Action       string `json:"action"`
	Installation struct {
		ID int64 `json:"id"`
	} `json:"installation"`
	Repository hookRepo `json:"repository"`
	Sender     struct {
		Login string `json:"login"`
	} `json:"sender"`

	// push
	Ref     string `json:"ref"`
	After   string `json:"after"`
	Deleted bool   `json:"deleted"`

	// pull_request
	Number      int `json:"number"`
	PullRequest struct {
		Head struct {
			Ref  string    `json:"ref"`
			SHA  string    `json:"sha"`
			Repo *hookRepo `json:"repo"`
		} `json:"head"`
		Base struct {
			Ref  string    `json:"ref"`
			Repo *hookRepo `json:"repo"`
		} `json:"base"`
	} `json:"pull_request"`

	// check_run
	CheckRun struct {
		ID           int64  `json:"id"`
		HeadSHA      string `json:"head_sha"`
		PullRequests []struct {
			Number int `json:"number"`
		} `json:"pull_requests"`
		CheckSuite struct {
			HeadBranch string `json:"head_branch"`
		} `json:"check_suite"`
	} `json:"check_run"`
	RequestedAction struct {
		Identifier string `json:"identifier"`
	} `json:"requested_action"`

	// installation_repositories
	RepositoriesRemoved []hookRepo `json:"repositories_removed"`
}

// ParseEvent maps (X-GitHub-Event, action) to an Event. Unknown events or
// actions, and tag or other non branch pushes, return ok=false. Call it only
// on a body whose signature has been verified.
func ParseEvent(event string, body []byte) (ev Event, ok bool, err error) {
	switch event {
	case "push", "pull_request", "check_run", "installation", "installation_repositories":
	default:
		return Event{}, false, nil
	}
	var p hookPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return Event{}, false, fmt.Errorf("parse %s event: %w", event, err)
	}
	ev = Event{InstallationID: p.Installation.ID, RepoID: p.Repository.ID, Repo: p.Repository.FullName, Sender: p.Sender.Login}
	switch event {
	case "push":
		branch, isBranch := strings.CutPrefix(p.Ref, "refs/heads/")
		if !isBranch {
			return Event{}, false, nil
		}
		ev.Branch = branch
		if p.Deleted {
			ev.Kind = EventBranchDeleted
		} else {
			ev.Kind, ev.SHA = EventPush, p.After
		}
	case "pull_request":
		switch p.Action {
		case "opened", "reopened", "synchronize":
			ev.Kind = EventPROpen
		case "closed":
			ev.Kind = EventPRClosed
		default:
			return Event{}, false, nil
		}
		pr := p.PullRequest
		ev.PR, ev.Branch, ev.HeadRef, ev.SHA = p.Number, pr.Base.Ref, pr.Head.Ref, pr.Head.SHA
		// A deleted head repo cannot be built or verified: treat it as a
		// closed fork PR.
		if pr.Head.Repo == nil {
			ev.Kind, ev.Fork = EventPRClosed, true
		} else {
			ev.Fork = pr.Base.Repo == nil || pr.Head.Repo.ID != pr.Base.Repo.ID
		}
	case "check_run":
		switch {
		case p.Action == "requested_action" && p.RequestedAction.Identifier == "approve":
			ev.Kind = EventApprove
		case p.Action == "rerequested":
			ev.Kind = EventRerun
		default:
			return Event{}, false, nil
		}
		ev.CheckRunID, ev.SHA, ev.HeadRef = p.CheckRun.ID, p.CheckRun.HeadSHA, p.CheckRun.CheckSuite.HeadBranch
		if len(p.CheckRun.PullRequests) > 0 {
			ev.PR = p.CheckRun.PullRequests[0].Number
		}
	case "installation":
		switch p.Action {
		case "deleted":
			ev.Kind = EventInstallGone
		case "suspend":
			ev.Kind = EventInstallSuspended
		case "unsuspend":
			ev.Kind = EventInstallUnsuspended
		default:
			return Event{}, false, nil
		}
	case "installation_repositories":
		if p.Action != "removed" {
			return Event{}, false, nil
		}
		ev.Kind = EventReposRemoved
		for _, r := range p.RepositoriesRemoved {
			ev.RepoIDs = append(ev.RepoIDs, r.ID)
		}
	}
	if ev.InstallationID <= 0 {
		return Event{}, false, fmt.Errorf("parse %s event: no installation id", event)
	}
	if ev.RepoScoped() && (ev.RepoID <= 0 || ev.Repo == "") {
		return Event{}, false, fmt.Errorf("parse %s event: no repository", event)
	}
	return ev, true, nil
}
