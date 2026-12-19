# syntax=docker/dockerfile:1

# Made by {{.Prog}} init. The comments tell what each step does; the
# Dockerfile reference is at https://docs.docker.com/reference/dockerfile/

ARG NODE_VERSION={{.version}}

FROM node:${NODE_VERSION}-slim AS base
WORKDIR /usr/src/app
{{if .corepack}}
# Corepack, which comes with Node, provides {{.pm}}.
RUN corepack enable
{{end}}
# The dependencies of production, in a stage of their own, so that they are
# installed again only when package.json or the lock file change.
FROM base AS deps
COPY package.json {{with .lock}}{{.}} {{end}}./
RUN --mount=type=cache,target={{.cache}} \
    {{.installProd}}
{{if .build}}
# The build stage has the dependencies of development too.
FROM deps AS build
RUN --mount=type=cache,target={{.cache}} \
    {{.install}}
COPY . .
RUN {{.build}}
{{end}}
FROM base AS final
ENV NODE_ENV=production

# Run as the user node of the image, which has no privileges.
USER node

COPY --chown=node:node . .
COPY --from=deps /usr/src/app/node_modules ./node_modules
{{if .build}}COPY --from=build /usr/src/app/{{.output}} ./{{.output}}
{{end}}
{{if .port}}
EXPOSE {{.containerPort}}
{{end}}
CMD {{exec .command}}
