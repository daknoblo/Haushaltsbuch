# syntax=docker/dockerfile:1

# Both base images are pinned to the digest they had when this line was written.
# A tag can be moved to different content under the same name, so a tag alone
# means the build is not reproducible and cannot be audited after the fact. The
# readable tag stays in front of the digest to say what the digest is; Docker
# resolves the digest and ignores the tag. Dependabot keeps both in step.
FROM --platform=$BUILDPLATFORM golang:1.26-alpine@sha256:ecb67f987aa1a57794c91d19ade7ae0209f2f0f5496aaef9e6ae85ddf92d02ab AS build
WORKDIR /src
RUN apk add --no-cache git ca-certificates
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=unknown
ARG DATE=unknown
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -buildvcs=false \
      -ldflags="-s -w \
        -X github.com/daknoblo/Haushaltsbuch/internal/version.Version=${VERSION} \
        -X github.com/daknoblo/Haushaltsbuch/internal/version.Commit=${COMMIT} \
        -X github.com/daknoblo/Haushaltsbuch/internal/version.Date=${DATE}" \
      -o /out/haushaltsbuch ./cmd/haushaltsbuch
# Docker seeds a fresh named volume from the image, so /appdata has to exist
# with nonroot ownership. The distroless runtime has no shell to create it.
RUN mkdir -p /out/appdata

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
WORKDIR /app
COPY --from=build /out/haushaltsbuch /app/haushaltsbuch
COPY --from=build --chown=65532:65532 /out/appdata /appdata
ENV TZ=Europe/Berlin
VOLUME ["/appdata"]
EXPOSE 8080
USER nonroot:nonroot
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD ["/app/haushaltsbuch", "-healthcheck"]
ENTRYPOINT ["/app/haushaltsbuch"]
