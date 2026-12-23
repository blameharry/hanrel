package deploy

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/validate"
)

var labelRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func h6(s string) string { sum := sha256.Sum256([]byte(s)); return hex.EncodeToString(sum[:])[:6] }

func mustLabel(t *testing.T, project, branch string) string {
	t.Helper()
	l, err := PreviewLabel(project, branch)
	if err != nil {
		t.Fatalf("PreviewLabel(%q, %q): %v", project, branch, err)
	}
	if !labelRe.MatchString(l) || strings.Contains(l, "--") {
		t.Fatalf("PreviewLabel(%q, %q) = %q is not a clean DNS label", project, branch, l)
	}
	return l
}

func TestPreviewLabel(t *testing.T) {
	if l := mustLabel(t, "web", "feature"); l != "web-git-feature" {
		t.Fatalf("got %q", l)
	}
	a, b, c := mustLabel(t, "web", "feat/a"), mustLabel(t, "web", "Feat-A"), mustLabel(t, "web", "feat-a")
	if a == b || b == c || a == c {
		t.Fatalf("labels collide: %q %q %q", a, b, c)
	}
	if c != "web-git-feat-a" || a != "web-git-feat-a-"+h6("feat/a") || b != "web-git-feat-a-"+h6("Feat-A") {
		t.Fatalf("only feat-a should be unhashed: %q %q %q", a, b, c)
	}
	if l := mustLabel(t, "web", "___"); l != "web-git-"+h6("___") {
		t.Fatalf("got %q", l)
	}
	long := strings.Repeat("a", 200)
	if l := mustLabel(t, "web", long); len(l) != 63 || !strings.HasSuffix(l, "-"+h6(long)) {
		t.Fatalf("got %q (%d)", l, len(l))
	}
	// A truncation that lands on a '-' must not leave "--" before the hash.
	dashy := strings.Repeat("ab-", 70)
	mustLabel(t, "web", dashy)
	mustLabel(t, strings.Repeat("p", 48), dashy)
	// A clean branch that already looks hashed takes the hashed form, so a
	// branch can never claim another branch's hashed label.
	victim := mustLabel(t, "web", "Feat-A")
	if forged := mustLabel(t, "web", strings.TrimPrefix(victim, "web-git-")); forged == victim {
		t.Fatalf("clean branch %q forged hashed label %q", strings.TrimPrefix(victim, "web-git-"), victim)
	}
	if l := mustLabel(t, "web", h6("___")); l == "web-git-"+h6("___") {
		t.Fatalf("bare hex branch forged the empty-slug label %q", l)
	}
}

func TestPreviewLabelDistinct(t *testing.T) {
	for _, br := range []string{"main", "feat/a", "pr-7", "PR", "pr/", "___", "git-x", "dpl-x", strings.Repeat("x", 100)} {
		l := mustLabel(t, "foo", br)
		if validate.ProjectName(l) == nil {
			t.Fatalf("branch label %q is a valid project name", l)
		}
	}
	pr, err := PRLabel("foo", 7)
	if err != nil || pr != "foo-git-pr-7" {
		t.Fatalf("PRLabel = %q, %v", pr, err)
	}
	if mustLabel(t, "foo", "pr-7") == pr {
		t.Fatalf("branch pr-7 took the PR label")
	}
	// A hashed slug of "pr" must not read as a PR label even if h6 is all digits.
	prRe := regexp.MustCompile(`^foo-git-pr-[0-9]+$`)
	for _, br := range []string{"PR", "pr/", "Pr", "pr_", "pR"} {
		if l := mustLabel(t, "foo", br); prRe.MatchString(l) {
			t.Fatalf("branch %q label %q has the PR shape", br, l)
		}
	}
	for _, n := range []int{0, -1} {
		if _, err := PRLabel("foo", n); !errors.Is(err, validate.ErrInvalid) {
			t.Fatalf("PRLabel(%d) err = %v", n, err)
		}
	}
}

func TestDeployLabel(t *testing.T) {
	re := regexp.MustCompile(`^web-dpl-[a-z2-7]{10}$`)
	a, err := DeployLabel("web", "dep-1")
	if err != nil || !re.MatchString(a) {
		t.Fatalf("DeployLabel = %q, %v", a, err)
	}
	if again, _ := DeployLabel("web", "dep-1"); again != a {
		t.Fatalf("not stable: %q %q", a, again)
	}
	if b, _ := DeployLabel("web", "dep-2"); b == a {
		t.Fatalf("two IDs share %q", a)
	}
	if l, err := DeployLabel(strings.Repeat("a", 48), "x"); err != nil || len(l) != 63 {
		t.Fatalf("48 char project: %q, %v", l, err)
	}
	long := strings.Repeat("a", 49)
	for name, f := range map[string]func() (string, error){
		"deploy":  func() (string, error) { return DeployLabel(long, "x") },
		"preview": func() (string, error) { return PreviewLabel(long, "main") },
		"pr":      func() (string, error) { return PRLabel(long, 1) },
	} {
		_, err := f()
		if !errors.Is(err, validate.ErrInvalid) || !strings.Contains(err.Error(), "at most 48 characters") {
			t.Fatalf("%s: 49 char project err = %v", name, err)
		}
	}
	if h := PreviewHost("web-git-main", "preview.example.com"); h != "web-git-main.preview.example.com" {
		t.Fatalf("PreviewHost = %q", h)
	}
}
