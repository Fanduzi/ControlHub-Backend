# syntax=docker/dockerfile:1

# Multi-stage pure-Go (CGO_ENABLED=0) production image for ControlHub.
#
# Modes:
#   1. API-only (default):
#        docker build -t controlhub:api .
#   2. Full-stack single binary (API + embedded Console SPA + migrate/bootstrap-admin CLI, zero Node.js):
#        make docker-build-single-binary CONSOLE_DIST=/abs/path/to/ControlHub-Frontend/dist IMAGE=controlhub:latest
#      or copy the built frontend dist/ into internal/consoleassets/dist/ and run:
#        docker build --build-arg BUILD_TAGS=console_embed --build-arg VERSION=v0.5.0 -t controlhub:latest .

FROM --platform=$BUILDPLATFORM golang:1.26-bookworm AS builder

ARG TARGETOS=linux
ARG TARGETARCH
ARG BUILD_TAGS=""
ARG VERSION=dev

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY internal ./internal
COPY migrations ./migrations

RUN mkdir -p /out/etc && \
    printf 'nonroot:x:65532:65532:nonroot:/:/sbin/nologin\n' > /out/etc/passwd && \
    printf 'nonroot:x:65532:\n' > /out/etc/group

RUN VERSION_LDFLAGS=""; \
    if [ -n "${VERSION}" ] && [ "${VERSION}" != "dev" ]; then \
        VERSION_LDFLAGS="-X main.buildVersion=${VERSION} -X github.com/fan/controlhub/internal/version.Version=${VERSION}"; \
    fi; \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
    go build -trimpath \
    ${BUILD_TAGS:+-tags "${BUILD_TAGS}"} \
    -ldflags="-s -w ${VERSION_LDFLAGS}" \
    -o /out/controlhub ./cmd/server

FROM scratch

COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
# Timezone data is embedded into /controlhub via `_ "time/tzdata"` in cmd/server/main.go;
# do not copy /usr/share/zoneinfo (~4 MB uncompressed) into the scratch image.
COPY --from=builder /out/etc/passwd /etc/passwd
COPY --from=builder /out/etc/group /etc/group
COPY --from=builder /out/controlhub /controlhub

ENV APP_PORT=8080
EXPOSE 8080

USER 65532:65532
ENTRYPOINT ["/controlhub"]
