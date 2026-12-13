"""Uses the service like a few people would."""

import os
import random
import re
import threading
import time
from pathlib import Path

import requests
from opentelemetry import trace

WEB = os.environ["WEB_URL"]
tracer = trace.get_tracer("share.visitor")
SAMPLES = sorted(Path("samples").iterdir())


def visit(name):
    while True:
        try:
            with requests.Session() as s:
                with tracer.start_as_current_span("log in"):
                    s.post(WEB + "/login", data={"user": name}).raise_for_status()
                for _ in range(random.randint(3, 8)):
                    time.sleep(random.uniform(0.5, 3))
                    act(s)
                with tracer.start_as_current_span("log out"):
                    s.post(WEB + "/logout")
        except requests.RequestException as e:
            print(name, e)
            time.sleep(3)


def act(s):
    with tracer.start_as_current_span("look at the list"):
        page = s.get(WEB + "/").text
    ids = re.findall(r'href="/files/([0-9a-f]+)"', page)
    time.sleep(random.uniform(0.3, 1))
    what = random.choices(["upload", "download", "share", "delete"], [3, 6, 1, 3 if len(ids) > 6 else 0])[0]
    if not ids:
        what = "upload"
    with tracer.start_as_current_span(what + " a file"):
        if what == "upload":
            f = random.choice(SAMPLES)
            s.post(WEB + "/upload", files={"file": (f.name, f.read_bytes())})
            return
        id = random.choice(ids)
        if what == "download":
            s.get(f"{WEB}/files/{id}")
        elif what == "delete":
            s.post(f"{WEB}/files/{id}/delete")
        else:
            page = s.post(f"{WEB}/files/{id}/share").text
            requests.get(re.search(r'href="(http[^"]+/s/[^"]+)"', page)[1])


if __name__ == "__main__":
    for name in ("aoi", "ren", "mia"):
        threading.Thread(target=visit, args=(name,)).start()
        print(name, "visits", WEB)
