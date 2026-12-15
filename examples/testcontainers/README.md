# Testcontainers with bacon

Tests of [testcontainers-go](https://golang.testcontainers.org/) against `bacon serve`. They are
a module of their own, so that bacon does not depend on Testcontainers.

```
bacon serve &                                   # or bacon service install
DOCKER_HOST=unix://$HOME/.bacon/docker.sock go test -v .
```

`go run ./leak` starts a container, a network and a volume and ends without removing them, as a
crashed test would. About ten seconds later Ryuk has removed them (`docker ps -a`).
