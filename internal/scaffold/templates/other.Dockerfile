# syntax=docker/dockerfile:1

# Made by {{.Prog}} init, which did not know the platform of this project:
# fill in the steps below. The Dockerfile reference is at
# https://docs.docker.com/reference/dockerfile/

FROM debian:trixie-slim

# Install what the application needs, for example:
# RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates && rm -rf /var/lib/apt/lists/*

WORKDIR /app
COPY . .

# Build the application, for example:
# RUN make

# Run as a user without privileges.
ARG UID=10001
RUN useradd --system --uid "${UID}" --no-create-home --shell /usr/sbin/nologin appuser
USER appuser
{{if .port}}
EXPOSE {{.containerPort}}
{{end}}
# The command that starts the application.
CMD ["echo", "Edit the CMD of the Dockerfile to start your application."]
