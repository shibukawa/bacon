"""Keeps files and what is known about them in a directory."""

import json
import os
import re
import time
from pathlib import Path

from flask import Flask, abort, jsonify, request, send_file
from waitress import serve

ROOT = Path("/files")
SLOW = int(os.environ.get("SLOW_MS", "0")) / 1000

app = Flask(__name__)


def path(id):
    if not re.fullmatch(r"[0-9a-f]{16}", id):
        abort(404)
    return ROOT / id


@app.get("/health")
def health():
    return "ok\n"


@app.get("/objects")
def objects():
    time.sleep(SLOW)
    found = [json.loads(p.read_text()) for p in ROOT.glob("*.json")]
    found = [m for m in found if m["owner"] == request.args["owner"]]
    return jsonify(sorted(found, key=lambda m: m["at"], reverse=True))


@app.put("/objects/<id>")
def put(id):
    p = path(id)
    meta = json.loads(request.headers["X-Meta"])
    p.write_bytes(request.get_data())
    p.with_suffix(".json").write_text(json.dumps(meta))
    return "", 201


@app.get("/objects/<id>")
def get(id):
    time.sleep(SLOW)
    p = path(id)
    if not p.exists():
        abort(404)
    meta = json.loads(p.with_suffix(".json").read_text())
    return send_file(p, mimetype=meta["type"], download_name=meta["name"], as_attachment=True)


@app.get("/objects/<id>/meta")
def meta(id):
    p = path(id).with_suffix(".json")
    if not p.exists():
        abort(404)
    return jsonify(json.loads(p.read_text()))


@app.delete("/objects/<id>")
def delete(id):
    p = path(id)
    p.unlink(missing_ok=True)
    p.with_suffix(".json").unlink(missing_ok=True)
    return "", 204


if __name__ == "__main__":
    serve(app, listen="*:80", threads=8)
