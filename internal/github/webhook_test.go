package github

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestVerifySignatureDocVector(t *testing.T) {
	err := VerifySignature([]byte("It's a Secret to Everybody"), []byte("Hello, World!"),
		"sha256=757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17")
	if err != nil {
		t.Fatal(err)
	}
}

func TestVerifySignatureRejects(t *testing.T) {
	secret, body := []byte("s3cret"), []byte(`{"a":1}`)
	sign := func(key, b []byte) string {
		m := hmac.New(sha256.New, key)
		m.Write(b)
		return hex.EncodeToString(m.Sum(nil))
	}
	good := sign(secret, body)
	for _, tc := range []struct {
		name   string
		secret []byte
		body   []byte
		header string
	}{
		{"missing", secret, body, ""},
		{"sha1 only", secret, body, "sha1=" + good[:40]},
		{"wrong secret", secret, body, "sha256=" + sign([]byte("other"), body)},
		{"body changed", secret, []byte(`{"a":2}`), "sha256=" + good},
		{"uppercase hex", secret, body, "sha256=" + strings.ToUpper(good)},
		{"empty secret", nil, body, "sha256=" + sign(nil, body)},
	} {
		if err := VerifySignature(tc.secret, tc.body, tc.header); !errors.Is(err, ErrSignature) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	if err := VerifySignature(secret, body, "sha256="+good); err != nil {
		t.Fatalf("control: %v", err)
	}
}

func TestParseEvent(t *testing.T) {
	const (
		head    = "2222222222222222222222222222222222222222"
		forkSHA = "cccccccccccccccccccccccccccccccccccccccc"
	)
	base := Event{InstallationID: 42, RepoID: 100, Repo: "octo/app", Sender: "alice"}
	with := func(f func(*Event)) *Event { e := base; f(&e); return &e }
	inst := func(k EventKind) *Event { return &Event{Kind: k, InstallationID: 42, Sender: "alice"} }
	cases := map[string]struct {
		event string
		want  *Event // nil: ok == false
	}{
		"push.json":         {"push", with(func(e *Event) { e.Kind, e.Branch, e.SHA = EventPush, "feat/a", head })},
		"push_deleted.json": {"push", with(func(e *Event) { e.Kind, e.Branch = EventBranchDeleted, "feat/a" })},
		"push_tag.json":     {"push", nil},
		"pr_opened.json": {"pull_request", with(func(e *Event) {
			e.Kind, e.PR, e.Branch, e.HeadRef, e.SHA = EventPROpen, 5, "main", "feat", strings.Repeat("a", 40)
		})},
		"pr_synchronize.json": {"pull_request", with(func(e *Event) {
			e.Kind, e.PR, e.Branch, e.HeadRef, e.SHA = EventPROpen, 5, "main", "feat", strings.Repeat("b", 40)
		})},
		"pr_closed.json": {"pull_request", with(func(e *Event) {
			e.Kind, e.PR, e.Branch, e.HeadRef, e.SHA = EventPRClosed, 5, "main", "feat", strings.Repeat("b", 40)
		})},
		"pr_fork_opened.json": {"pull_request", with(func(e *Event) {
			e.Kind, e.PR, e.Branch, e.HeadRef, e.SHA, e.Fork = EventPROpen, 5, "main", "feat", forkSHA, true
		})},
		"pr_fork_synchronize.json": {"pull_request", with(func(e *Event) {
			e.Kind, e.PR, e.Branch, e.HeadRef, e.SHA, e.Fork = EventPROpen, 5, "main", "feat", strings.Repeat("d", 40), true
		})},
		"pr_fork_closed.json": {"pull_request", with(func(e *Event) {
			e.Kind, e.PR, e.Branch, e.HeadRef, e.SHA, e.Fork = EventPRClosed, 5, "main", "feat", strings.Repeat("d", 40), true
		})},
		"pr_head_repo_null.json": {"pull_request", with(func(e *Event) {
			e.Kind, e.PR, e.Branch, e.HeadRef, e.SHA, e.Fork = EventPRClosed, 5, "main", "feat", strings.Repeat("e", 40), true
		})},
		"pr_edited.json": {"pull_request", nil},
		"check_run_approve.json": {"check_run", with(func(e *Event) {
			e.Kind, e.Sender, e.CheckRunID, e.SHA, e.HeadRef, e.PR = EventApprove, "bob", 777, forkSHA, "feat", 5
		})},
		"check_run_rerequested.json": {"check_run", with(func(e *Event) {
			e.Kind, e.Sender, e.CheckRunID, e.SHA, e.HeadRef = EventRerun, "bob", 777, forkSHA, "feat"
		})},
		"installation_deleted.json":   {"installation", inst(EventInstallGone)},
		"installation_suspend.json":   {"installation", inst(EventInstallSuspended)},
		"installation_unsuspend.json": {"installation", inst(EventInstallUnsuspended)},
		"installation_repositories_removed.json": {"installation_repositories", func() *Event {
			e := inst(EventReposRemoved)
			e.RepoIDs = []int64{100, 101}
			return e
		}()},
	}
	files, _ := filepath.Glob("testdata/*.json")
	if len(files) != len(cases) {
		t.Fatalf("%d testdata files, %d cases", len(files), len(cases))
	}
	for _, f := range files {
		tc, found := cases[filepath.Base(f)]
		if !found {
			t.Errorf("%s: no case", f)
			continue
		}
		body, err := os.ReadFile(f) // #nosec G304 -- testdata glob
		if err != nil {
			t.Fatal(err)
		}
		ev, ok, err := ParseEvent(tc.event, body)
		if err != nil {
			t.Errorf("%s: %v", f, err)
			continue
		}
		if tc.want == nil {
			if ok {
				t.Errorf("%s: ok, want ignored: %+v", f, ev)
			}
			continue
		}
		if !ok || !reflect.DeepEqual(ev, *tc.want) {
			t.Errorf("%s: ok=%v\n got %+v\nwant %+v", f, ok, ev, *tc.want)
		}
	}
}

func TestParseEventUnknownAndMalformed(t *testing.T) {
	if _, ok, err := ParseEvent("issues", []byte(`not json`)); ok || err != nil {
		t.Fatalf("unknown event: ok=%v err=%v", ok, err)
	}
	if _, _, err := ParseEvent("push", []byte(`{`)); err == nil {
		t.Fatal("malformed push parsed")
	}
	if _, _, err := ParseEvent("push", []byte(`{"ref":"refs/heads/main","after":"x","repository":{"id":1,"full_name":"a/b"}}`)); err == nil {
		t.Fatal("push without an installation parsed")
	}
	if _, _, err := ParseEvent("push", []byte(`{"ref":"refs/heads/main","after":"x","installation":{"id":1}}`)); err == nil {
		t.Fatal("push without a repository parsed")
	}
}

// TestParseRealPayloads pins ParseEvent to deliveries recorded from real
// GitHub in the Task 17 smoke test (testdata/real, emails and signatures
// scrubbed). Notably a fork PR's check_run requested_action carries no
// pull_requests and no head_branch: hanrel finds the PR by check run id.
func TestParseRealPayloads(t *testing.T) {
	const (
		inst   = 196436694
		repoID = 1508305746
		repo   = "blameharry/hanrel-smoke"
	)
	ev := func(kind EventKind, sender string, f func(*Event)) *Event {
		e := &Event{Kind: kind, InstallationID: inst, RepoID: repoID, Repo: repo, Sender: sender}
		f(e)
		return e
	}
	pr := func(kind EventKind, sender string, n int, head, sha string, fork bool) *Event {
		return ev(kind, sender, func(e *Event) { e.PR, e.Branch, e.HeadRef, e.SHA, e.Fork = n, "main", head, sha, fork })
	}
	cases := map[string]struct {
		event string
		want  *Event // nil: ignored
	}{
		"push_main.json":                     {"push", ev(EventPush, "blameharry", func(e *Event) { e.Branch, e.SHA = "main", "da4390d6c3109763120d97ee99b4baf33f8ed407" })},
		"push_branch.json":                   {"push", ev(EventPush, "blameharry", func(e *Event) { e.Branch, e.SHA = "feat-one", "19d6d18d440607ff891989b87b6d9a4918259675" })},
		"push_deleted.json":                  {"push", ev(EventBranchDeleted, "blameharry", func(e *Event) { e.Branch = "feat-one" })},
		"pull_request_opened.json":           {"pull_request", pr(EventPROpen, "blameharry", 1, "feat-one", "19d6d18d440607ff891989b87b6d9a4918259675", false)},
		"pull_request_synchronize.json":      {"pull_request", pr(EventPROpen, "blameharry", 1, "feat-one", "b72a65bda25ed3b7697824a4f2c25b0215cf338d", false)},
		"pull_request_closed.json":           {"pull_request", pr(EventPRClosed, "blameharry", 1, "feat-one", "b72a65bda25ed3b7697824a4f2c25b0215cf338d", false)},
		"pull_request_opened_fork.json":      {"pull_request", pr(EventPROpen, "harshitsinghbhandari", 2, "fork-change", "87df1a6498971416e20bbf7763b626ca357c995a", true)},
		"pull_request_synchronize_fork.json": {"pull_request", pr(EventPROpen, "harshitsinghbhandari", 2, "fork-change", "79f33417a05d6d432718ccb17ec72ac81345802e", true)},
		"pull_request_closed_fork.json":      {"pull_request", pr(EventPRClosed, "blameharry", 2, "fork-change", "79f33417a05d6d432718ccb17ec72ac81345802e", true)},
		"check_run_requested_action.json": {"check_run", ev(EventApprove, "blameharry", func(e *Event) {
			e.CheckRunID, e.SHA = 158410442724, "87df1a6498971416e20bbf7763b626ca357c995a"
		})},
		"check_run_created.json":     {"check_run", nil},
		"check_suite_requested.json": {"check_suite", nil},
		"installation_created.json":  {"installation", nil},
		"ping.json":                  {"ping", nil},
	}
	files, _ := filepath.Glob("testdata/real/*.json")
	files = slices.DeleteFunc(files, func(f string) bool { return strings.HasPrefix(filepath.Base(f), "headers_") })
	if len(files) != len(cases) {
		t.Fatalf("%d real payloads, %d cases", len(files), len(cases))
	}
	for _, f := range files {
		tc, found := cases[filepath.Base(f)]
		if !found {
			t.Errorf("%s: no case", f)
			continue
		}
		body, err := os.ReadFile(f) // #nosec G304 -- testdata glob
		if err != nil {
			t.Fatal(err)
		}
		got, ok, err := ParseEvent(tc.event, body)
		if err != nil {
			t.Errorf("%s: %v", f, err)
			continue
		}
		if tc.want == nil {
			if ok {
				t.Errorf("%s: ok, want ignored: %+v", f, got)
			}
			continue
		}
		if !ok || !reflect.DeepEqual(got, *tc.want) {
			t.Errorf("%s: ok=%v\n got %+v\nwant %+v", f, ok, got, *tc.want)
		}
	}
}
