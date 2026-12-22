package github

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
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
