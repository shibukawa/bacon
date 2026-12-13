"""The web page: log in, upload files, download and share them."""

import hashlib
import json
import os
import secrets
import time
from contextlib import contextmanager

import grpc
import redis
import requests
from flask import Flask, Response, abort, redirect, render_template, request, url_for
from opentelemetry import trace
from opentelemetry.instrumentation.utils import suppress_instrumentation
from opentelemetry.trace import Status, StatusCode
from waitress import serve

import inspector_pb2 as pb
import inspector_pb2_grpc as rpc

STORAGE = os.environ["STORAGE_URL"]
SESSION_TIME = 3600
SHARE_TIME = 24 * 3600
LIST_TIME = 60
BODY_TIME = 300
SMALL = 256 << 10  # larger files are not cached

app = Flask(__name__)
app.config["MAX_CONTENT_LENGTH"] = 20 << 20
tracer = trace.get_tracer("share.web")
sessions = redis.Redis("session", decode_responses=True)
cache = redis.Redis("cache", socket_connect_timeout=0.5, socket_timeout=0.5, retry=None)
inspector = rpc.InspectorStub(grpc.insecure_channel(os.environ["INSPECTOR"]))


# The instrumentation of Redis gives each command a span, but without keys and
# values: "SETEX ? ? ?". These spans around it tell what it was for. Nothing
# else shows that, as the traffic with Redis does not say who asked, and the
# page looks the same with and without the cache.


@contextmanager
def cache_span(name, **attributes):
    """Goes on without the cache if it does not answer."""
    with tracer.start_as_current_span(name, attributes=attributes) as span:
        try:
            yield span
        except redis.RedisError as e:
            span.record_exception(e)
            span.set_status(Status(StatusCode.ERROR, "the cache does not answer"))


def cached(key, ttl, load):
    """Returns the value of the key, from load if it is not in the cache."""
    with cache_span("cache read", **{"cache.key": key}) as span:
        value = cache.get(key)
        span.update_name("cache miss" if value is None else "cache hit")
        span.set_attribute("cache.hit", value is not None)
        if value is not None:
            span.set_attributes({"cache.bytes": len(value), "cache.expires_in_s": cache.ttl(key)})
            return value
    value = load()
    if len(value) <= SMALL:
        with cache_span("cache write", **{"cache.key": key, "cache.bytes": len(value), "cache.expires_in_s": ttl}):
            cache.setex(key, ttl, value)
    return value


def forget(*keys):
    with cache_span("cache delete", **{"cache.keys": ", ".join(keys)}) as span:
        span.set_attribute("cache.deleted", cache.delete(*keys))


def short(token):
    """Names a session in traces. The token itself would let others log in."""
    return hashlib.sha256(token.encode()).hexdigest()[:8]


def user():
    """Returns the name of who is logged in, or None."""
    token = request.cookies.get("session")
    if not token:
        return None
    with tracer.start_as_current_span("session read") as span:
        s = sessions.hgetall("session:" + token)
        span.set_attributes({"session.id": short(token), "session.found": bool(s)})
        if not s:
            return None
        views = sessions.hincrby("session:" + token, "views", 1)
        sessions.expire("session:" + token, SESSION_TIME)
        span.set_attributes({"session.user": s["user"], "session.views": views, "session.expires_in_s": SESSION_TIME})
    return s["user"]


def need_user():
    return user() or abort(redirect(url_for("index")))


def storage(method, path, **args):
    r = requests.request(method, STORAGE + path, timeout=10, **args)
    if r.status_code == 404:
        abort(404)
    r.raise_for_status()
    return r


def files_of(owner):
    return json.loads(cached("list:" + owner, LIST_TIME, lambda: storage("GET", "/objects", params={"owner": owner}).content))


def about(id):
    return json.loads(cached("meta:" + id, BODY_TIME, lambda: storage("GET", f"/objects/{id}/meta").content))


def send(id, meta):
    body = cached("body:" + id, BODY_TIME, lambda: storage("GET", f"/objects/{id}").content)
    r = Response(body, mimetype=meta["type"])
    r.headers.set("Content-Disposition", "attachment", filename=meta["name"])
    return r


@app.get("/health")
def health():
    with suppress_instrumentation():  # no traces of these
        sessions.ping()
    return "ok\n"


@app.get("/")
def index():
    name = user()
    return render_template("index.html", user=name, files=files_of(name) if name else [])


@app.post("/login")
def login():
    name = request.form["user"].strip()[:40]
    if not name:
        return redirect(url_for("index"))
    token = secrets.token_urlsafe(24)
    with tracer.start_as_current_span("session write", attributes={"session.id": short(token), "session.user": name}):
        sessions.hset("session:" + token, mapping={"user": name, "since": int(time.time()), "views": 0})
        sessions.expire("session:" + token, SESSION_TIME)
    r = redirect(url_for("index"))
    r.set_cookie("session", token, httponly=True, samesite="Lax", max_age=SESSION_TIME)
    return r


@app.post("/logout")
def logout():
    if token := request.cookies.get("session"):
        with tracer.start_as_current_span("session delete", attributes={"session.id": short(token)}):
            sessions.delete("session:" + token)
    r = redirect(url_for("index"))
    r.delete_cookie("session")
    return r


@app.post("/upload")
def upload():
    owner = need_user()
    for f in request.files.getlist("file"):
        if not f.filename:
            continue
        body, id = f.read(), secrets.token_hex(8)
        meta = {"id": id, "owner": owner, "name": f.filename, "type": f.mimetype, "size": len(body), "at": time.time()}
        try:
            report = inspector.Inspect(pb.File(name=f.filename, content=body), timeout=5)
            meta |= {"kind": report.kind, "summary": report.summary, "sha256": report.sha256}
        except grpc.RpcError as e:  # it is stored all the same
            meta |= {"kind": "?", "summary": e.details(), "sha256": ""}
            trace.get_current_span().set_status(Status(StatusCode.ERROR, "the file was not inspected"))
        storage("PUT", "/objects/" + id, data=body, headers={"Content-Type": f.mimetype, "X-Meta": json.dumps(meta)})
    forget("list:" + owner)
    return redirect(url_for("index"))


def own(id):
    owner, meta = need_user(), about(id)
    if meta["owner"] != owner:
        abort(404)
    return meta


@app.get("/files/<id>")
def download(id):
    return send(id, own(id))


@app.post("/files/<id>/delete")
def delete(id):
    meta = own(id)
    storage("DELETE", "/objects/" + id)
    forget("list:" + meta["owner"], "meta:" + id, "body:" + id)
    return redirect(url_for("index"))


@app.post("/files/<id>/share")
def share(id):
    meta, token = own(id), secrets.token_urlsafe(9)
    with tracer.start_as_current_span("share write", attributes={"share.file": id, "share.expires_in_s": SHARE_TIME}):
        sessions.setex("share:" + token, SHARE_TIME, id)
    return render_template("share.html", file=meta, url=url_for("shared", token=token, _external=True))


@app.get("/s/<token>")
def shared(token):
    with tracer.start_as_current_span("share read") as span:
        id = sessions.get("share:" + token)
        span.set_attribute("share.found", id is not None)
    if id is None:
        abort(404)
    return send(id, about(id))


if __name__ == "__main__":
    serve(app, listen="*:80", threads=16)
