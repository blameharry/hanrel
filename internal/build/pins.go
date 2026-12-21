package build

import _ "embed"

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

// bunVersion is the newest bun release older than two weeks on 2026-12-21
// (1.5.0 was three days old), the same age floor railpack's mise uses.
const bunVersion = "1.4.5"

// plannerDockerfile builds the image railpack prepare runs in.
//
//go:embed planner/Dockerfile
var plannerDockerfile []byte
