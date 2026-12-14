# Share: a sample to try the monitor with

A small service to upload, download and share files. Much of what it does cannot be seen from
outside: it reads a session for each request and keeps lists and files in a cache. The monitor of
bacon shows it.

```
visitor ──> web ──> session    Redis: who is logged in, shared links
(optional)   ├────> cache      Redis: lists for 60 s, files up to 256 KB for 5 min
             ├────> inspector  gRPC: kind and hash of a file
             └────> storage    HTTP: the files, 40 ms away
```

It is an example, not a service to run for others: there are no passwords.

## Start

With `bacon serve` running, in this directory:

```
set DOCKER_HOST=tcp://127.0.0.1:2375
docker compose --profile traffic up -d --build
bacon ui
```

Open <http://127.0.0.1:8080> and upload something from `samples`. With `--profile traffic` three
visitors use the service all the time; leave it out to see only what you do yourself.

`docker compose --profile traffic down -v` deletes it all again.

## What to look at

- **Map**: an upload goes from `web` to `session`, `inspector`, `storage` and `cache`. Requests appear
  while they run.
- **Was it in the cache?** Load the list twice within a minute. Under Traces, the first has a `cache miss`,
  40 ms in `storage` and a `cache write`; the second only a `cache hit`. Click the span to see the key
  and how long the entry lasts.
- **Who was it?** The spans `session read` and `session write` have the user and the number of pages that
  were looked at. They have a hash in place of the token, with which others could log in.
- **Without the cache**: `docker compose stop cache`. The page still works, the spans of the cache are
  red, and the lists take longer. `docker compose start cache` brings it back.
- **A restart**: `docker compose restart session`. You are still logged in, as this Redis writes to a volume.
- **An error in between**: save a text that starts with `PK` as `x.docx` and upload it. The upload works,
  but the trace shows that `inspector` refused it.
- **Files**: turn on "Keep files" on the Files page and upload `samples/report.docx`. It appears twice: on
  its way to `web`, and from there to `storage`.
- **Health**: all services but `inspector` and `visitor` have a health check.

## How it is made visible

The programs are Python. `opentelemetry-instrument` in the [Dockerfile](Dockerfile) adds spans for Flask,
requests, gRPC and Redis, and the label `bacon.otel: "1"` in [compose.yaml](compose.yaml) tells it to send
them to the monitor. For Redis, these spans have only the command (`SETEX ? ? ?`), so [web.py](web.py) puts
its own around them, with the key, hit or miss and the time that is left. These few lines are all that the
sample has for the monitor.

The files in `samples` are from the tests of [bdf](https://github.com/shibukawa/bdf), except for
`members.csv`, `notes.md` and `settings.json`.
