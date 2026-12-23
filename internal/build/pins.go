package build

import (
	_ "embed"

	"github.com/blameharry/hanrel/internal/runtime"
)

// Every image hanrel names is pinned by its multi-arch index digest (from
// docker buildx imagetools inspect), so amd64 and arm64 hosts pull the same
// thing. Bump a pin by editing the tag and digest together.

// RailpackVersion is the planner (internal/build/planner) and frontend
// version. They move together: the frontend must match the plan format.
const RailpackVersion = "v0.46.1"

const railpackFrontend = "ghcr.io/railwayapp/railpack-frontend:v0.46.1@sha256:b496b103f716c43992c61bb525411f505942136811c336b30329421a038a59ef"

// railpackImages maps every builder/runtime ref the v0.46.1 planner emits (by
// tag, mise-<railpack core/mise/version.txt>) to the same ref pinned by digest.
var railpackImages = map[string]string{
	"ghcr.io/railwayapp/railpack-builder:mise-2026.12.3": "ghcr.io/railwayapp/railpack-builder:mise-2026.12.3@sha256:c7858fd8caa250c9189be588ca0d6e248dcd50dbd95e9de499c5dfd8502c8f4b",
	"ghcr.io/railwayapp/railpack-runtime:mise-2026.12.3": "ghcr.io/railwayapp/railpack-runtime:mise-2026.12.3@sha256:7f7fbd3a4210230c4691a5b200dd82c9bf30e8d13cd867000f530e3e96c87215",
}

const nodeImage = "node:24.24.0-bookworm-slim@sha256:57701ab7c5e907b8a28c043c4ae5dad66156fc2016bc05602f07d688cf2c0202"

const nginxImage = "nginxinc/nginx-unprivileged:1.31.7-alpine@sha256:b5047b9b76845eac124358373c6852377c52e4b05834a47647e955dd91cb8f1e"

// BuildKitVersion is the per-team rootless builder (moby/buildkit) release.
const BuildKitVersion = "v0.35.2"

// buildkitImage is the rootless BuildKit image every team builder runs.
const buildkitImage = "moby/buildkit:" + BuildKitVersion + "-rootless@sha256:0d706fe3ed5604c894881c3c2b15a15f786f90520c3e40d3954b93c03db52585"

// frontendAllow is buildkitd.toml's gateway allowlist: exactly these two
// repositories (repo Dockerfiles' docker/dockerfile and the Railpack frontend).
var frontendAllow = []string{"docker.io/docker/dockerfile", "ghcr.io/railwayapp/railpack-frontend"}

// bunVersion is the newest bun release older than two weeks on 2026-12-21
// (1.5.0 was three days old), the same age floor railpack's mise uses.
const bunVersion = "1.4.5"

// bunSHA256 is bun's SHASUMS256.txt for bunVersion, by TARGETARCH: the glibc
// release zips the templates download (x64 baseline also runs on CPUs
// without AVX2). Bump with bunVersion.
var bunSHA256 = map[string]string{
	"amd64": "dcb23a18a1c2fff12d57bcef696dbbb42eb67fde29f43816ecb595459a24c463", // bun-linux-x64-baseline.zip
	"arm64": "18656a3bf0ea5641f5796ae4213b75255579a70a0fded2f337933785568cdf84", // bun-linux-aarch64.zip
}

// esbuildVersion bundles api/ functions, only while the image builds.
const esbuildVersion = "0.28.2"

// esbuildSHA256 is the sha256 of esbuild's npm tarballs for esbuildVersion, by
// TARGETARCH, taken from files whose sha512 matched the registry's
// dist.integrity. Bump with esbuildVersion.
var esbuildSHA256 = map[string]string{
	"amd64": "9573bb2233aab0f9ea7647d5cca9726113cc1768de61d66b17267f4db84488f6", // @esbuild/linux-x64
	"arm64": "a96dbfa41d3ef5dbd1ef22b1c10d5187be9267e86093a870f06402a7ec931596", // @esbuild/linux-arm64
}

// alpineImage fetches and checks the bun and esbuild binaries (wget, unzip, sha256sum).
const alpineImage = runtime.HelperImage

// plannerDockerfile builds the image railpack prepare runs in.
//
//go:embed planner/Dockerfile
var plannerDockerfile []byte
