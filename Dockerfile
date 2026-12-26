############################
# STEP 0 Go toolchain
############################
# Written literally in the builder FROM below, not held in an ARG: Dependabot's
# docker ecosystem cannot bump a version interpolated from a build argument.
# Pinned to a MINOR version, not a full patch version, because the image is
# only rebuilt on a release tag: a full patch pin is a value that ages between
# releases. 1.26.4 once sat in the old ARG long enough to miss the
# 1.26.5/1.26.6 stdlib batch (GO-2026-5026, GO-2026-5972, GO-2026-6088..6091)
# and kept shipping an unpatched binary. `1.27` resolves to the newest 1.27.x at
# build time, which is what you want when builds are rare. Dependabot keeps the
# precision, so it proposes the next minor (`1.28-trixie`), not each patch.
# The flip side: a Go patch release reaches the image only through a new tag
# (`govulncheck -mode=binary` on the shipped binary says when one is due).
# go.mod holds the Go version CI builds and tests with (its `toolchain` line if
# it has one, else its `go` line), and this minor must be that one's:
# Dependabot's gomod ecosystem does not move it, so finish a next-minor PR by
# raising that line in the same PR (the test job fails until the two agree).

############################
# STEP 1 build the binary
############################
# Runs on the build platform: CGO is off, so Go cross-compiles for the target
# and no emulation is needed.
FROM --platform=$BUILDPLATFORM golang:1.27-trixie AS builder

LABEL maintainer="Tomas Prochazka <tomas.prochazka5d@gmail.com>"

WORKDIR /app

ENV GOOS=linux \
    CGO_ENABLED=0
ARG TARGETARCH

# No external dependencies (stdlib only), so there is no go.sum and no
# `go mod download` step — copy the source and build.
COPY . .
RUN --mount=type=cache,target=/root/.cache/go-build \
    GOARCH=${TARGETARCH} go build -trimpath -o /out/rill-deploy-shim .

############################
# STEP 2 build a small image
############################
FROM gcr.io/distroless/static:nonroot

COPY --from=builder /out/rill-deploy-shim /bin/rill-deploy-shim

USER nonroot:nonroot

EXPOSE 9009

ENTRYPOINT ["/bin/rill-deploy-shim"]
