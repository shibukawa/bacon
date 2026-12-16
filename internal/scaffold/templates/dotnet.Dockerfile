# syntax=docker/dockerfile:1

# Made by {{.Prog}} init. The comments tell what each step does; the
# Dockerfile reference is at https://docs.docker.com/reference/dockerfile/

ARG DOTNET_VERSION={{.version}}

# The build stage has the SDK; only what dotnet publish makes goes on.
FROM mcr.microsoft.com/dotnet/sdk:${DOTNET_VERSION} AS build
WORKDIR /source
COPY . .
RUN --mount=type=cache,id=nuget,target=/root/.nuget/packages \
    dotnet publish "{{.project}}" --configuration Release --output /app

# The final stage has only the runtime of ASP.NET Core.
FROM mcr.microsoft.com/dotnet/aspnet:${DOTNET_VERSION} AS final
WORKDIR /app
COPY --from=build /app .

# Run as the user of the image (APP_UID), which has no privileges.
USER $APP_UID
{{if .port}}
ENV ASPNETCORE_HTTP_PORTS={{.containerPort}}
EXPOSE {{.containerPort}}
{{end}}
ENTRYPOINT ["dotnet", "{{.assembly}}.dll"]
