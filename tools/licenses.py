#!/usr/bin/env python3
"""Lists the Go modules in what bacon ships, with their licenses, for the
build page of the documentation (website/content/licenses.json).

    python3 tools/licenses.py [DOCKER_CLI_DIR]

- bacon: the modules linked into cmd/... for every system that bacon is
  built for (with and without cgo), marked direct if go.mod requires them
  without "// indirect".
- gui: what the tray app adds.
- contrib: the modules of the docker command (cli, compose, buildx) that
  bacon-contrib builds, read from the licenses/ directory of its package:
  DOCKER_CLI_DIR, by default $BACON_HOME/docker-cli (bacon install docker-cli
  puts it there).

The license of each module is recognized from its LICENSE file (or COPYING,
LICENCE); a file that is not recognized is listed as "other".
"""

import json
import os
import re
import subprocess
import sys
from datetime import date

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
TAGS = {".": "bdf_nowebpenc,bdf_nowoff2enc", "gui": "purego"}  # as the installers build them
TARGETS = {
    ".": ["windows/arm64", "windows/amd64", "darwin/arm64", "linux/amd64", "linux/arm64"],
    "gui": ["windows/arm64", "windows/amd64", "darwin/arm64", "linux/amd64"],
}


def go(args, cwd, env=None):
    e = dict(os.environ, **(env or {}))
    return subprocess.run(["go", *args], cwd=cwd, env=e, check=True, capture_output=True, text=True).stdout


def linked(mod):
    """Module paths linked into the packages of mod, over all targets."""
    cwd = os.path.join(ROOT, mod)
    pkgs = "./cmd/..." if mod == "." else "./..."
    out = set()
    for t in TARGETS[mod]:
        goos, goarch = t.split("/")
        for cgo in "01":
            try:
                s = go(["list", "-tags", TAGS[mod], "-deps", "-f", "{{with .Module}}{{if not .Main}}{{.Path}}{{end}}{{end}}", pkgs],
                       cwd, {"GOOS": goos, "GOARCH": goarch, "CGO_ENABLED": cgo})
            except subprocess.CalledProcessError:
                continue
            out.update(l for l in s.split() if l)
    return out


def direct(mod):
    s = open(os.path.join(ROOT, mod, "go.mod")).read()
    found = set()
    for block in re.findall(r"require \((.*?)\)", s, re.S) + re.findall(r"^require ([^(\n]+)$", s, re.M):
        for line in block.splitlines():
            f = line.split()
            if len(f) >= 2 and "// indirect" not in line:
                found.add(f[0])
    return found


def details(mod, paths):
    """Version and directory of each module, from the module cache."""
    cwd = os.path.join(ROOT, mod)
    s = go(["list", "-m", "-json", *sorted(paths)], cwd)
    out = {}
    for m in json.loads("[" + re.sub(r"}\s*{", "},{", s) + "]"):
        r = m.get("Replace") or m
        out[m["Path"]] = (m.get("Version", ""), r.get("Dir", ""))
    return out


def classify(text):
    t = re.sub(r"\s+", " ", text)
    found = []
    if "Apache License" in t and ("Version 2.0" in t or "version 2.0" in t):
        found.append("Apache-2.0")
    if "Mozilla Public License" in t and "2.0" in t:
        found.append("MPL-2.0")
    if "Permission is hereby granted, free of charge" in t:
        found.append("MIT")
    if "Redistribution and use in source and binary forms" in t:
        found.append("BSD-3-Clause" if re.search(r"Neither the name|names of its contributors|name of the copyright holder", t) else "BSD-2-Clause")
    if re.search(r"Permission to use, copy, modify, and(/or)? distribute this software for any purpose", t):
        found.append("ISC")
    # The MPL names the LGPL among its secondary licenses: not a license of its own then.
    if "GNU LESSER GENERAL PUBLIC LICENSE" in t.upper() and "MPL-2.0" not in found:
        found.append("LGPL")
    if "This is free and unencumbered software released into the public domain" in t:
        found.append("Unlicense")
    if "CC0" in t and "Creative Commons" in t:
        found.append("CC0-1.0")
    return " / ".join(dict.fromkeys(found)) or "other"


def license_of(d):
    if not d or not os.path.isdir(d):
        return "unknown"
    texts = []
    for name in sorted(os.listdir(d)):
        if re.match(r"(?i)^(licen[cs]e|copying|unlicense)", name) and os.path.isfile(os.path.join(d, name)):
            texts.append(open(os.path.join(d, name), errors="replace").read())
    return classify("\n".join(texts)) if texts else "unknown"


def go_modules(mod, exclude=()):
    paths = linked(mod) - set(exclude) - {"github.com/shibukawa/bacon"}
    direct_ = direct(mod)
    info = details(mod, paths)
    return [
        {"path": p, "version": info[p][0], "license": license_of(info[p][1]), "direct": p in direct_}
        for p in sorted(paths, key=lambda p: (p not in direct_, p.lower()))
    ]


def contrib(base):
    out = {}
    for prog in ("cli", "compose", "buildx"):
        root = os.path.join(base, prog, "modules")
        mods = []
        for d, _, files in os.walk(root):
            if any(re.match(r"(?i)^(licen[cs]e|copying|unlicense)", f) for f in files):
                mods.append({"path": os.path.relpath(d, root).replace(os.sep, "/"), "license": license_of(d)})
        out[prog] = sorted(mods, key=lambda m: m["path"].lower())
    return out


def bacon_home():
    """Where bacon keeps its store (internal/home)."""
    user = os.path.expanduser("~")
    old = os.path.join(user, ".bacon")
    if os.path.isdir(old):
        return old
    if sys.platform == "win32":
        base = os.environ.get("LOCALAPPDATA", "")
    elif sys.platform == "darwin":
        base = os.path.join(user, "Library", "Application Support")
    else:
        base = os.environ.get("XDG_DATA_HOME", "")
        if not os.path.isabs(base):
            base = os.path.join(user, ".local", "share")
    return os.path.join(base, "bacon") if os.path.isabs(base) else old


def main():
    home = os.environ.get("BACON_HOME") or bacon_home()
    cli = sys.argv[1] if len(sys.argv) > 1 else os.path.join(home, "docker-cli")
    bacon = go_modules(".")
    data = {
        "date": date.today().isoformat(),
        "bacon": bacon,
        "gui": go_modules("gui", exclude=[m["path"] for m in bacon]),
        "contrib": contrib(os.path.join(cli, "licenses")),
    }
    out = os.path.join(ROOT, "website", "content", "licenses.json")
    with open(out, "w") as f:
        json.dump(data, f, indent=1)
        f.write("\n")
    n = {k: len(v) for k, v in data["contrib"].items()}
    print(f"bacon {len(bacon)} ({sum(m['direct'] for m in bacon)} direct), gui +{len(data['gui'])}, contrib {n}: {out}")


if __name__ == "__main__":
    main()
