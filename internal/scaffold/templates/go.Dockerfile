# syntax=docker/dockerfile:1

# Made by {{.Prog}} init. The comments tell what each step does; the
# Dockerfile reference is at https://docs.docker.com/reference/dockerfile/

ARG GO_VERSION={{.version}}

# The build stage has the Go toolchain; only the program goes on.
FROM golang:${GO_VERSION} AS build
WORKDIR /src

# Download the modules in a step of their own, so that they are downloaded
# again only when go.mod or go.sum change.
COPY go.mod go.sum* ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY . .
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -o /bin/server {{.main}}

# The final stage is a small image with only what the program needs.
FROM alpine:3 AS final
RUN apk --no-cache add ca-certificates tzdata

# Run as a user without privileges.
ARG UID=10001
RUN adduser -D -H -u "${UID}" -g "" -s /sbin/nologin appuser
USER appuser

COPY --from=build /bin/server /bin/server
{{if .port}}
EXPOSE {{.containerPort}}
{{end}}
ENTRYPOINT ["/bin/server"]
