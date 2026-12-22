package build

import (
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestPinsAreDigests(t *testing.T) {
	digest := regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)
	for name, ref := range map[string]string{"railpackFrontend": railpackFrontend, "nodeImage": nodeImage, "nginxImage": nginxImage} {
		if !digest.MatchString(ref) {
			t.Errorf("%s = %q, want a ref pinned by digest", name, ref)
		}
	}
	if len(railpackImages) == 0 {
		t.Error("railpackImages is empty")
	}
	for tag, ref := range railpackImages {
		if !strings.HasPrefix(tag, "ghcr.io/railwayapp/railpack-") {
			t.Errorf("railpackImages key %q is not a railpack image", tag)
		}
		if !digest.MatchString(ref) || !strings.HasPrefix(ref, tag+"@") {
			t.Errorf("railpackImages[%q] = %q, want the same ref pinned by digest", tag, ref)
		}
	}
	if !regexp.MustCompile(`^\d+\.\d+\.\d+$`).MatchString(bunVersion) {
		t.Errorf("bunVersion = %q, want x.y.z", bunVersion)
	}
	if !digest.MatchString(alpineImage) {
		t.Errorf("alpineImage = %q, want a ref pinned by digest", alpineImage)
	}
	for _, arch := range []string{"amd64", "arm64"} {
		if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(bunSHA256[arch]) {
			t.Errorf("bunSHA256[%s] = %q, want a sha256", arch, bunSHA256[arch])
		}
	}
	if !regexp.MustCompile(`^moby/buildkit:` + regexp.QuoteMeta(BuildKitVersion) + `-rootless@sha256:[0-9a-f]{64}$`).MatchString(buildkitImage) {
		t.Errorf("buildkitImage = %q, want moby/buildkit:%s-rootless pinned by digest", buildkitImage, BuildKitVersion)
	}
	if want := []string{"docker.io/docker/dockerfile", "ghcr.io/railwayapp/railpack-frontend"}; !slices.Equal(frontendAllow, want) {
		t.Errorf("frontendAllow = %q, want exactly %q", frontendAllow, want)
	}
	if !strings.HasPrefix(railpackFrontend, "ghcr.io/railwayapp/railpack-frontend:"+RailpackVersion+"@") {
		t.Errorf("frontend %q does not match RailpackVersion %s", railpackFrontend, RailpackVersion)
	}

	sha := regexp.MustCompile(`^ARG [A-Z0-9_]+_SHA256=(.*)$`)
	hex64 := regexp.MustCompile(`^[0-9a-f]{64}$`)
	froms, sums := 0, 0
	for line := range strings.Lines(string(plannerDockerfile)) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "FROM ") {
			froms++
			if !strings.Contains(line, "@sha256:") {
				t.Errorf("planner Dockerfile: %q is not pinned by digest", line)
			}
		}
		if m := sha.FindStringSubmatch(line); m != nil {
			sums++
			if !hex64.MatchString(m[1]) {
				t.Errorf("planner Dockerfile: %q is not a sha256", line)
			}
		}
	}
	if froms == 0 || sums < 4 {
		t.Errorf("planner Dockerfile: %d FROM lines, %d sha256 args; want both arches of railpack and mise checked", froms, sums)
	}
	if !strings.Contains(string(plannerDockerfile), "RAILPACK_VERSION="+strings.TrimPrefix(RailpackVersion, "v")) {
		t.Error("planner Dockerfile railpack version differs from RailpackVersion")
	}
}
