FROM --platform=$BUILDPLATFORM golang:1.27.5-bookworm@sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e AS generator
WORKDIR /app

COPY go.mod /app/go.mod
COPY go.sum /app/go.sum
COPY plugin/api/go.mod /app/plugin/api/go.mod
COPY plugin/api/go.sum /app/plugin/api/go.sum
COPY plugin/sdk/go.mod /app/plugin/sdk/go.mod
COPY plugin/sdk/go.sum /app/plugin/sdk/go.sum
RUN go mod download
COPY ./ ./
RUN make auth/oidc/static/tailwind.min.js
RUN make manifests
RUN make ui

FROM generator AS builder
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=latest
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH VERSION=$VERSION make go-build

FROM flanksource/base-image:0.6.0@sha256:6cae0a4bbba7e7e16674a55751c8161c11d5ebdd23f596f93e669f835ee1e034
WORKDIR /app

COPY --from=builder /app/.bin/incident-commander /app
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/

# Report actions resolve a relative file.path against the working directory, so
# playbooks can reference the shipped templates as report/<Name>.tsx.
COPY report /app/report

RUN /app/incident-commander go-offline
ENTRYPOINT ["/app/incident-commander"]
