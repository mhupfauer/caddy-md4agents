# syntax=docker/dockerfile:1.29

# We build with an explicit modern Go toolchain (not caddy:builder) so the
# resulting binary's embedded buildinfo points at a Go stdlib without the
# CVEs of older toolchains. Runtime stays on the official
# caddy image; override either tag to pin a release.
ARG GO_BUILDER_TAG=1.27-alpine
ARG CADDY_RUNTIME_TAG=latest
# Pinned to a tagged xcaddy release so `go install` resolves the version
# through Go's checksum database (sumdb) and the build is reproducible.
ARG XCADDY_VERSION=v0.4.7

# ----- build stage -----------------------------------------------------------
# Runs on the build host's own architecture ($BUILDPLATFORM) and cross-compiles
# for the target with GOOS/GOARCH. Multi-arch builds therefore never compile
# under QEMU emulation (which made arm64 builds 5-10x slower).
FROM --platform=$BUILDPLATFORM golang:${GO_BUILDER_TAG} AS builder

# Re-declare so the global default is visible inside RUN (Dockerfile ARGs
# defined before the first FROM are only usable in FROM lines themselves).
ARG XCADDY_VERSION
# Set by BuildKit for each requested platform.
ARG TARGETOS
ARG TARGETARCH
ARG TARGETVARIANT

# git is required by `go install` / xcaddy to fetch module sources.
RUN apk add --no-cache git ca-certificates

# Install xcaddy into $GOPATH/bin (on PATH in the golang image).
RUN go install github.com/caddyserver/xcaddy/cmd/xcaddy@${XCADDY_VERSION}

WORKDIR /src
COPY . .

# xcaddy: compose Caddy with our handler against the local module path,
# so CI builds verify the *current* commit instead of fetching from a
# public git ref that might be racing this PR. The Caddy version is read
# from go.mod (single source of truth) and passed to xcaddy explicitly —
# otherwise xcaddy pins the latest *release*, which lags behind a
# pseudo-version pin used to pull an unreleased upstream security fix, and
# the runtime binary would ship the vulnerable version.
RUN CADDY_VERSION="$(go list -m -f '{{.Version}}' github.com/caddyserver/caddy/v2)" \
 && export CGO_ENABLED=0 GOOS="$TARGETOS" GOARCH="$TARGETARCH" \
 && if [ "$TARGETARCH" = "arm" ]; then export GOARM="${TARGETVARIANT#v}"; fi \
 && xcaddy build "$CADDY_VERSION" \
    --with github.com/mhupfauer/caddy-md4agents=/src \
    --output /out/caddy

# Smoke test inside the builder so a regression aborts the build before
# we ever publish the runtime image. The embedded buildinfo is readable for
# any target architecture: it must contain this plugin and the go.mod Caddy
# version. The binary itself can only run when target == build platform
# (CI's `xcaddy build` job runs list-modules on every PR as well).
ARG BUILDPLATFORM
ARG TARGETPLATFORM
RUN CADDY_VERSION="$(go list -m -f '{{.Version}}' github.com/caddyserver/caddy/v2)" \
 && go version -m /out/caddy | grep -q 'github.com/mhupfauer/caddy-md4agents' \
 && go version -m /out/caddy | grep -Eq "github.com/caddyserver/caddy/v2[[:space:]]+${CADDY_VERSION}" \
 && if [ "$TARGETPLATFORM" = "$BUILDPLATFORM" ]; then \
      /out/caddy version \
      && /out/caddy list-modules | grep -q '^http.handlers.markdown_for_agents$'; \
    fi

# ----- runtime stage ---------------------------------------------------------
# docker.yml excludes this stage from the build cache by name (`no-cache-filters`):
# a cached `apk upgrade` layer would keep shipping old packages until the base
# image changes. Keep the two in sync when renaming.
FROM caddy:${CADDY_RUNTIME_TAG} AS runtime

# Pull patched c-ares/curl/openssl (and their libs, when present) from the
# Alpine repo to clear the c-ares, curl, and openssl CVEs flagged against
# the base image.
# libcurl/libcrypto/libssl are not separate packages on all Alpine versions,
# so fall back to the always-present curl/openssl packages.
RUN apk upgrade --no-cache busybox c-ares curl libcurl openssl libcrypto3 libssl3 zlib 2>/dev/null \
 || apk upgrade --no-cache busybox c-ares curl openssl zlib

COPY --from=builder /out/caddy /usr/bin/caddy

EXPOSE 80 443 443/udp

LABEL org.opencontainers.image.title="caddy-md4agents" \
      org.opencontainers.image.description="Caddy v2 + the markdown_for_agents handler" \
      org.opencontainers.image.source="https://github.com/mhupfauer/caddy-md4agents" \
      org.opencontainers.image.licenses="MIT"
