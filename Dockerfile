FROM --platform=$BUILDPLATFORM golang:1.27@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a AS builder
ARG TARGETOS
ARG TARGETARCH

WORKDIR /workspace
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -o /plugin ./main.go

# pg_doorman for in-place upgrade delivery: both architectures, because a
# pooler pod may run on a different arch than the plugin pod serving it.
FROM --platform=linux/amd64 ghcr.io/ozontech/pg_doorman:v3.11.0@sha256:b4c32c60e4267bbfe5ddd138c53a16e9f2e143fc64d7b3fae879b711d0db8578 AS doorman-amd64
FROM --platform=linux/arm64 ghcr.io/ozontech/pg_doorman:v3.11.0@sha256:b4c32c60e4267bbfe5ddd138c53a16e9f2e143fc64d7b3fae879b711d0db8578 AS doorman-arm64

FROM --platform=$BUILDPLATFORM golang:1.27@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a AS binaries
# E2E_BINARY_MARKER appends bytes to produce a content-distinct binary of the
# same version: e2e exercises the delivery/upgrade machinery without needing
# a second upstream release with a compatible config schema.
ARG E2E_BINARY_MARKER=""
COPY --from=doorman-amd64 /usr/bin/pg_doorman /binaries/amd64/pg_doorman
COPY --from=doorman-arm64 /usr/bin/pg_doorman /binaries/arm64/pg_doorman
RUN if [ -n "$E2E_BINARY_MARKER" ]; then \
      printf '%s' "$E2E_BINARY_MARKER" >> /binaries/amd64/pg_doorman && \
      printf '%s' "$E2E_BINARY_MARKER" >> /binaries/arm64/pg_doorman; \
    fi

# Not the static image: the plugin runs pg_doorman to test configs, and that
# needs glibc.
FROM gcr.io/distroless/cc-debian13:nonroot@sha256:147226966a55b5d45e282d5c504872f2b0abcc2ef2a3a7eba44f8e175f872bdd
COPY --from=builder /plugin /plugin
COPY --from=binaries /binaries /binaries
WORKDIR /
USER 10001:10001
ENTRYPOINT ["/plugin"]
