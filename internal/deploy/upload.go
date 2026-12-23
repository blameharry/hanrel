package deploy

import (
	"context"
	"regexp"
	"strings"

	"github.com/blameharry/hanrel/internal/store"
)

// Upload is a directory someone uploaded (build.Unpack). Its deploys have no
// commit, and a ref that says where they came from.
type Upload struct {
	Dir string
	// Who is shown in the deploy's ref, an email address or a token's ID; WhoID
	// is the user's or token's ID.
	Who, WhoID string
}

func (u Upload) ref() string { return "from a local directory by " + u.Who }

const uploadBranches = ".local/"

// IsUploadBranch reports whether a preview of branch is of uploads.
func IsUploadBranch(branch string) bool { return strings.HasPrefix(branch, uploadBranches) }

var notBranchRe = regexp.MustCompile(`[^a-z0-9]+`)

// branch is the name of u's preview: each person has one in a project. Git has
// no branch with a part that starts with a dot, so no push ever takes it over.
func (u Upload) branch() string {
	name, _, _ := strings.Cut(strings.ToLower(u.Who), "@")
	return uploadBranches + strings.Trim(notBranchRe.ReplaceAllString(name, "-"), "-") + "-" + u.WhoID
}

// PrepareUpload is PrepareService of a directory. Run it with ExecuteUpload.
func (d *Deployer) PrepareUpload(svc store.Service, u Upload) (store.Deploy, error) {
	dep, err := d.prepare(svc, u.ref(), "")
	if err == nil {
		d.setUpload(dep.ID, u.Dir)
	}
	return dep, err
}

// UploadHost is the host of the preview u's deploys go to.
func (d *Deployer) UploadHost(p store.Project, u Upload) (string, error) {
	l, err := PreviewLabel(p.Name, u.branch())
	return d.previewHost(l), err
}

func (d *Deployer) setUpload(deployID, dir string) {
	if dir == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.uploads == nil {
		d.uploads = map[string]string{}
	}
	d.uploads[deployID] = dir
}

// upload is the directory deployID builds, "" for one from git.
func (d *Deployer) upload(deployID string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.uploads[deployID]
}

// ExecuteUpload is Execute, and forgets the directory afterwards.
func (d *Deployer) ExecuteUpload(ctx context.Context, dep store.Deploy) (store.Deploy, error) {
	defer func() {
		d.mu.Lock()
		delete(d.uploads, dep.ID)
		d.mu.Unlock()
	}()
	return d.Execute(ctx, dep)
}
