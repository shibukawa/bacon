# syntax=docker/dockerfile:1

# Made by {{.Prog}} init. The comments tell what each step does; the
# Dockerfile reference is at https://docs.docker.com/reference/dockerfile/

ARG PYTHON_VERSION={{.version}}
FROM python:${PYTHON_VERSION}-slim

# No .pyc files in the container, and output that is not held back, so that
# logs show at once.
ENV PYTHONDONTWRITEBYTECODE=1
ENV PYTHONUNBUFFERED=1

WORKDIR /app

# Run as a user without privileges.
ARG UID=10001
RUN useradd --system --uid "${UID}" --no-create-home --shell /usr/sbin/nologin appuser
{{if .requirements}}
# Install the dependencies in a step of their own, so that they are installed
# again only when requirements.txt changes.
RUN --mount=type=cache,target=/root/.cache/pip \
    --mount=type=bind,source=requirements.txt,target=requirements.txt \
    python -m pip install -r requirements.txt

COPY . .
{{else}}
COPY . .
RUN --mount=type=cache,target=/root/.cache/pip \
    python -m pip install .
{{end}}
USER appuser
{{if .port}}
EXPOSE {{.containerPort}}
{{end}}
CMD {{exec .command}}
