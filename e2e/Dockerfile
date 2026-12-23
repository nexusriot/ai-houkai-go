# Hermetic end-to-end test images. Build context is the repository root.
# `make e2e` builds and runs both targets:
#
#   static  FROM scratch: the four release binaries and the compiled tests,
#           with a stand-in embedder. Proves the binaries need nothing else.
#   model   Alpine with Ollama and the default all-minilm model, so the same
#           tests, and those about meaning, run on real embeddings.
#
#   docker build -f e2e/Dockerfile --target model -t ai-houkai-e2e:model .
#   docker run --rm --network none --read-only --tmpfs /tmp \
#       --cap-drop ALL --user 65534:65534 ai-houkai-e2e:model
#
# The network is only used while BUILDING. The tests run with no network, a
# read-only root and an unprivileged user.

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

# The model is fetched by content hash, not by tag, so it cannot change under
# the tests. Mode 0555 because --chmod also sets it on the directories made.
# all-minilm.manifest.json is what Ollama's registry serves for it.
FROM alpine:3.24 AS model
RUN apk add --no-cache ollama
ARG BLOBS=https://registry.ollama.ai/v2/library/all-minilm/blobs
ADD --chmod=0555 --checksum=sha256:797b70c4edf85907fe0a49eb85811256f65fa0f7bf52166b147fd16be2be4662 \
    ${BLOBS}/sha256:797b70c4edf85907fe0a49eb85811256f65fa0f7bf52166b147fd16be2be4662 \
    /models/blobs/sha256-797b70c4edf85907fe0a49eb85811256f65fa0f7bf52166b147fd16be2be4662
ADD --chmod=0555 --checksum=sha256:548455b7265836afeea130cfc8919fa3311af2a55b9fec3cbd04e811bb600ee8 \
    ${BLOBS}/sha256:548455b7265836afeea130cfc8919fa3311af2a55b9fec3cbd04e811bb600ee8 \
    /models/blobs/sha256-548455b7265836afeea130cfc8919fa3311af2a55b9fec3cbd04e811bb600ee8
ADD --chmod=0555 --checksum=sha256:c71d239df91726fc519c6eb72d318ec65820627232b2f796219e87dcf35d0ab4 \
    ${BLOBS}/sha256:c71d239df91726fc519c6eb72d318ec65820627232b2f796219e87dcf35d0ab4 \
    /models/blobs/sha256-c71d239df91726fc519c6eb72d318ec65820627232b2f796219e87dcf35d0ab4
ADD --chmod=0555 --checksum=sha256:85011998c600549934d2b696d7f0cb5078192b56f6c954f6987bf9228870017e \
    ${BLOBS}/sha256:85011998c600549934d2b696d7f0cb5078192b56f6c954f6987bf9228870017e \
    /models/blobs/sha256-85011998c600549934d2b696d7f0cb5078192b56f6c954f6987bf9228870017e
COPY --chmod=0555 e2e/all-minilm.manifest.json /models/manifests/registry.ollama.ai/library/all-minilm/latest
COPY --from=build /out/bin/ /e2e/bin/
COPY --from=build /out/e2e.test /e2e/e2e.test
ENV HOUKAI_E2E_BIN_DIR=/e2e/bin \
    HOUKAI_E2E_HERMETIC=1 \
    HOUKAI_E2E_VERSION=e2e-test \
    HOUKAI_E2E_OLLAMA=/usr/bin/ollama \
    OLLAMA_MODELS=/models
ENTRYPOINT ["/e2e/e2e.test"]
CMD ["-test.v"]

FROM scratch AS static
COPY --from=build /out/bin/ /e2e/bin/
COPY --from=build /out/e2e.test /e2e/e2e.test
ENV HOUKAI_E2E_BIN_DIR=/e2e/bin \
    HOUKAI_E2E_HERMETIC=1 \
    HOUKAI_E2E_VERSION=e2e-test
ENTRYPOINT ["/e2e/e2e.test"]
CMD ["-test.v"]
