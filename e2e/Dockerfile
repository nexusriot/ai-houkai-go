# Hermetic end-to-end test image. Build context is the repository root:
#
#   docker build -f e2e/Dockerfile -t ai-houkai-e2e .
#   docker run --rm --network none --read-only --tmpfs /tmp \
#       --cap-drop ALL --user 65534:65534 ai-houkai-e2e
#
# (`make e2e` does both.) The network is only used while BUILDING, to fetch the
# base image and Go modules. The tests themselves run from a scratch image that
# holds nothing but the three release binaries and the compiled test binary,
# with no network, a read-only root and an unprivileged user.

ARG GO_VERSION=1.25

FROM golang:${GO_VERSION}-alpine AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOFLAGS=-trimpath

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY . .
# Same flags as scripts/build.sh, so the binaries under test are built the way
# the released ones are. The version is pinned so the test can assert on it.
ARG VERSION=e2e-test
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    LDFLAGS="-s -w -X github.com/nexusriot/ai-houkai-go/internal/version.Version=${VERSION}" && \
    go build -ldflags "$LDFLAGS" -o /out/bin/ ./cmd/... && \
    go test -c -tags e2e -o /out/e2e.test ./e2e

FROM scratch
COPY --from=build /out/bin/ /e2e/bin/
COPY --from=build /out/e2e.test /e2e/e2e.test
ENV HOUKAI_E2E_BIN_DIR=/e2e/bin \
    HOUKAI_E2E_HERMETIC=1 \
    HOUKAI_E2E_VERSION=e2e-test
ENTRYPOINT ["/e2e/e2e.test"]
CMD ["-test.v"]
