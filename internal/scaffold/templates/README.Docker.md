# {{.Platform}} in a container

These files were made by `{{.Prog}} init`:

- `Dockerfile` builds the image of the application.
- `compose.yaml` runs it.
- `.dockerignore` keeps files out of the build.

## Run the application

```
{{.Prog}} compose up --build
```
{{if .port}}
The application is then at http://localhost:{{.port}}.
{{end}}
## Build the image alone

```
{{.Prog}} build -t myapp .
{{.Prog}} run --rm{{if .port}} -p {{.port}}:{{.containerPort}}{{end}} myapp
```

## More

- [Dockerfile reference](https://docs.docker.com/reference/dockerfile/)
- [Compose file reference](https://docs.docker.com/reference/compose-file/)
