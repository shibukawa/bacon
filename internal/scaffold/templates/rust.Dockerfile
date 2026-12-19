# syntax=docker/dockerfile:1

# Made by {{.Prog}} init. The comments tell what each step does; the
# Dockerfile reference is at https://docs.docker.com/reference/dockerfile/

ARG RUST_VERSION={{.version}}

# The build stage has the Rust toolchain; only the program goes on.
FROM rust:${RUST_VERSION}-slim-trixie AS build
WORKDIR /app
COPY . .

# target is a cache, which the image does not keep: the program is copied out
# of it.
RUN --mount=type=cache,target=/app/target \
    --mount=type=cache,target=/usr/local/cargo/git/db \
    --mount=type=cache,target=/usr/local/cargo/registry \
    cargo build {{if .locked}}--locked {{end}}--release && \
    cp ./target/release/{{.binary}} /bin/server

# The final stage has the same Debian as the build stage, for the C library.
FROM debian:trixie-slim AS final

# Run as a user without privileges.
ARG UID=10001
RUN useradd --system --uid "${UID}" --no-create-home --shell /usr/sbin/nologin appuser
USER appuser

COPY --from=build /bin/server /bin/server
{{if .port}}
EXPOSE {{.containerPort}}
{{end}}
CMD ["/bin/server"]
