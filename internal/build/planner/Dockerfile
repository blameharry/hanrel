# hanrel railpack planner: railpack v0.46.1 plus the mise version it pins
# (core/mise/version.txt), both checked against sha256 values recorded here.
# Bump both together with RailpackVersion in internal/build/pins.go.
FROM alpine:3.23.8@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2 AS fetch
ARG TARGETARCH
ARG RAILPACK_VERSION=0.46.1
ARG MISE_VERSION=2026.12.3
# railpack checksums.txt, v0.46.1
ARG RAILPACK_AMD64_SHA256=3430e5a918f53b8a55aa3a9ee7f8265c1438947ecc587bc7491397cf1d372a60
ARG RAILPACK_ARM64_SHA256=caec7d54b001862d87df480fe6b1d27991bc91910c16dfbc4cb4e65179d355ba
# mise SHASUMS256.txt, v2026.12.3
ARG MISE_AMD64_SHA256=17e3120b67781b93da3d49c0dc62e287f2576e338b32f5d1c3095c9de7d2ba1e
ARG MISE_ARM64_SHA256=7777120ca0a3fb2f0394122fe25a556b7b84a7b450cd18a340fb825cbd1b99b4
WORKDIR /dl
RUN set -eu; \
    case "$TARGETARCH" in \
      amd64) rp=x86_64; m=x64; rpsum=$RAILPACK_AMD64_SHA256; msum=$MISE_AMD64_SHA256 ;; \
      arm64) rp=arm64; m=arm64; rpsum=$RAILPACK_ARM64_SHA256; msum=$MISE_ARM64_SHA256 ;; \
      *) echo "unsupported arch $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    rpf="railpack-v${RAILPACK_VERSION}-${rp}-unknown-linux-musl.tar.gz"; \
    mf="mise-v${MISE_VERSION}-linux-${m}-musl.tar.gz"; \
    wget -q "https://github.com/railwayapp/railpack/releases/download/v${RAILPACK_VERSION}/${rpf}"; \
    wget -q "https://github.com/jdx/mise/releases/download/v${MISE_VERSION}/${mf}"; \
    printf '%s  %s\n%s  %s\n' "$rpsum" "$rpf" "$msum" "$mf" | sha256sum -c -; \
    mkdir -p out/rp out/railpack/mise; \
    tar -xzf "$rpf" -C out/rp; \
    tar -xzf "$mf" -O mise/bin/mise > "out/railpack/mise/mise-${MISE_VERSION}"; \
    install -m 0755 out/rp/railpack out/railpack-bin; \
    chmod 0755 "out/railpack/mise/mise-${MISE_VERSION}"

FROM gcr.io/distroless/static-debian12:latest@sha256:d75cdd72874d4790092fcb1b058493ecf6bb5bf2b2b897045b00ff01d91843f2
COPY --from=fetch /dl/out/railpack-bin /usr/local/bin/railpack
# railpack's constant mise install dir (core/mise InstallDir, issue #867).
# It must be writable at run time (lock files, mise cache/data/state dirs),
# so the planner runs without --read-only.
COPY --from=fetch --chown=65532:65532 /dl/out/railpack /tmp/railpack
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/railpack"]
