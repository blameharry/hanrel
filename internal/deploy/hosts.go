package deploy

import (
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/blameharry/hanrel/internal/store"
	"github.com/blameharry/hanrel/internal/validate"
)

// maxPreviewProject is the longest project name with preview URLs:
// <project>-dpl-<10> must fit a 63 char label.
const maxPreviewProject = 63 - len("-dpl-") - 10

var (
	nonLabelRun = regexp.MustCompile(`[^a-z0-9]+`)
	prSlug      = regexp.MustCompile(`^pr-[0-9]+$`)
	hashLike    = regexp.MustCompile(`(^|-)[0-9a-f]{6}$`)
	b32         = base32.StdEncoding.WithPadding(base32.NoPadding)
)

func previewProject(project string) error {
	if err := validate.ProjectName(project); err != nil {
		return err
	}
	if len(project) > maxPreviewProject {
		return fmt.Errorf("%w: project name: preview URLs need names of at most %d characters", validate.ErrInvalid, maxPreviewProject)
	}
	return nil
}

// ServiceLabel is the label a service's hosts derive from: the project name
// for the primary, <project>-<service> for any other.
func ServiceLabel(p store.Project, svc store.Service) string {
	if svc.Primary {
		return p.Name
	}
	return p.Name + "-" + svc.Name
}

// BranchLabel is the label of svc's branch (or pull request) host in pv.
func BranchLabel(p store.Project, svc store.Service, pv store.Preview) (string, error) {
	switch {
	case svc.Primary && pv.Label != "":
		return pv.Label, nil
	case pv.PR != 0:
		return PRLabel(ServiceLabel(p, svc), pv.PR)
	}
	return PreviewLabel(ServiceLabel(p, svc), pv.Branch)
}

// PreviewLabel is the branch label: <project>-git-<slug> when branch is already a
// clean lowercase label that fits, else <project>-git-<slug-truncated>-<h6>,
// h6 = first 6 hex of sha256(branch). ErrInvalid if even the hashed form cannot fit 63.
//
// The three label shapes after "<project>-git-" never overlap: PR labels are
// pr-<digits>; hashed labels end in -<6 hex> (or are bare 6 hex) and never
// have the body "pr-<digits>"; clean labels are neither, because a clean slug
// that matches either shape takes the hashed form.
// ponytail: two branches with the same truncated slug and the same 24 bit h6
// share a label (grindable by someone who can push branches); the routes
// table's UNIQUE host turns that into a failed preview, not a takeover.
func PreviewLabel(project, branch string) (string, error) {
	if err := previewProject(project); err != nil {
		return "", err
	}
	prefix := project + "-git-"
	slug := strings.Trim(nonLabelRun.ReplaceAllString(strings.ToLower(branch), "-"), "-")
	if slug == branch && slug != "" && len(prefix)+len(slug) <= 63 && !prSlug.MatchString(slug) && !hashLike.MatchString(slug) {
		return prefix + slug, nil
	}
	sum := sha256.Sum256([]byte(branch))
	h := hex.EncodeToString(sum[:3])
	slug = strings.TrimRight(slug[:min(len(slug), 63-len(prefix)-len("-")-len(h))], "-")
	if slug == "" || slug == "pr" { // "pr-<h6>" would read as a PR label when h6 is all digits
		return prefix + h, nil
	}
	return prefix + slug + "-" + h, nil
}

// PRLabel is <project>-git-pr-<n>.
func PRLabel(project string, pr int) (string, error) {
	if err := previewProject(project); err != nil {
		return "", err
	}
	l := project + "-git-pr-" + strconv.Itoa(pr)
	if pr < 1 || len(l) > 63 {
		return "", fmt.Errorf("%w: pull request number", validate.ErrInvalid)
	}
	return l, nil
}

// DeployLabel is <project>-dpl-<10 lowercase base32 of sha256(deployID)>.
func DeployLabel(project, deployID string) (string, error) {
	if err := previewProject(project); err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(deployID))
	return project + "-dpl-" + strings.ToLower(b32.EncodeToString(sum[:])[:10]), nil
}

// PreviewHost is label + "." + previewDomain.
func PreviewHost(label, previewDomain string) string { return label + "." + previewDomain }
