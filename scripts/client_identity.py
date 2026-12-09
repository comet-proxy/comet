#!/usr/bin/env python3
"""Extract the Copilot CLI's client identity from its npm package.

No public API reports the X-GitHub-Api-Version the Copilot CLI sends: it is a
string inside the CLI's native module. This reads it out of the release, for
.github/workflows/client-identity.yml (see DESIGN.md 8.5).

  client_identity.py latest
      print the "latest" dist-tag of @github/copilot (a plain X.Y.Z)
  client_identity.py compare A B
      print older, same or newer: how version A orders against B
  client_identity.py extract [--version V] [--published FILE] [--workdir DIR]
      download @github/copilot-linux-x64 V (default: latest), verify its
      integrity, read the identity, print it as JSON

Layout read (checked by hand on 1.0.123): the platform package holds
package/copilot, a Node single executable application. Its app is the SEA
asset "copilot.tgz": the last occurrence of that name in the executable is
followed by an 8-byte little-endian length and that many bytes of gzip tar.
In that tar, package/prebuilds/linux-x64/runtime.node holds
"X-GitHub-Api-Version<date>" and package/cli-main.js the integration id.

Python 3 standard library only. Nothing from the package is executed or
extracted by name: members are read into files this script names.
"""

import argparse
import base64
import datetime
import hashlib
import json
import mmap
import os
import re
import shutil
import sys
import tarfile
import tempfile
import urllib.request

REGISTRY = os.environ.get("NPM_REGISTRY", "https://registry.npmjs.org").rstrip("/")
PKG = "@github/copilot"
PLATFORM_PKG = "@github/copilot-linux-x64"

SEA_ASSET = b"copilot.tgz"
EXE_MEMBER = "package/copilot"
RUNTIME_MEMBER = "package/prebuilds/linux-x64/runtime.node"
NATIVE_MEMBER = "package/prebuilds/linux-x64/cli-native.node"
CLI_MAIN_MEMBER = "package/cli-main.js"

INTEGRATION_ID = "copilot-developer-cli"
# the id as a string literal assigned in cli-main.js, in any quote style the
# bundler may emit: ="id", ='id' or =`id` (spaces around = allowed)
INTEGRATION_RE = re.compile(rb"""=\s*(["'`])""" + re.escape(INTEGRATION_ID.encode()) + rb"\1")
UA_MARK = b") term/"  # copilot/<ver> (client/github/cli <os> <node>) term/<term>
# case-sensitive: the lowercase x-github-api-version is GitHub REST's, not Copilot's
API_RE = re.compile(rb"X-GitHub-Api-Version(\d{4}-\d{2}-\d{2})")
# X.Y.Z without leading zeros (npm would not publish 1.0.0130); ASCII digits
# only ([0-9], not \d, which matches any Unicode digit in a str pattern)
VERSION_RE = re.compile(r"(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)")

MAX_JSON = 4 << 20
MAX_TARBALL = 1 << 30
MAX_MEMBER = 1 << 30
API_AHEAD = datetime.timedelta(days=2)


class Fail(Exception):
    """A check failed: nothing is published."""


def version_tuple(v):
    if not isinstance(v, str) or not VERSION_RE.fullmatch(v):
        raise Fail(f"not a plain X.Y.Z version: {v!r}")
    return tuple(int(x) for x in v.split("."))


def api_date(v, today=None):
    if not isinstance(v, str) or not re.fullmatch(r"[0-9]{4}-[0-9]{2}-[0-9]{2}", v):
        raise Fail(f"not a YYYY-MM-DD API version: {v!r}")
    try:
        d = datetime.date.fromisoformat(v)
    except ValueError:
        raise Fail(f"not a real date: {v!r}") from None
    today = today or datetime.datetime.now(datetime.timezone.utc).date()
    if d > today + API_AHEAD:
        raise Fail(f"API version {v} is in the future")
    return d


def http_get(url, max_bytes=MAX_JSON):
    req = urllib.request.Request(url, headers={"Accept": "application/json", "User-Agent": "comet-client-identity"})
    with urllib.request.urlopen(req, timeout=60) as r:
        b = r.read(max_bytes + 1)
    if len(b) > max_bytes:
        raise Fail(f"{url}: response too large")
    return b


def get_json(url):
    try:
        return json.loads(http_get(url))
    except ValueError:
        raise Fail(f"{url}: not JSON") from None


def latest_from_tags(tags):
    if not isinstance(tags, dict) or "latest" not in tags:
        raise Fail("dist-tags have no latest")
    v = tags["latest"]
    version_tuple(v)
    return v


def compare(a, b):
    """'older', 'same' or 'newer': a against b, both plain X.Y.Z."""
    ta, tb = version_tuple(a), version_tuple(b)
    return "older" if ta < tb else "newer" if ta > tb else "same"


def latest():
    return latest_from_tags(get_json(f"{REGISTRY}/-/package/{PKG}/dist-tags"))


def check_integrity(path, integrity):
    """Verifies an npm sha512 integrity string; returns the hex digest."""
    if not isinstance(integrity, str) or not integrity.startswith("sha512-"):
        raise Fail(f"no sha512 integrity: {integrity!r}")
    h = hashlib.sha512()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    if base64.b64encode(h.digest()).decode() != integrity[len("sha512-"):]:
        raise Fail("tarball does not match its integrity")
    return h.hexdigest()


def download(url, dest):
    req = urllib.request.Request(url, headers={"User-Agent": "comet-client-identity"})
    n = 0
    with urllib.request.urlopen(req, timeout=300) as r, open(dest, "wb") as f:
        for chunk in iter(lambda: r.read(1 << 20), b""):
            n += len(chunk)
            if n > MAX_TARBALL:
                raise Fail(f"{url}: larger than {MAX_TARBALL} bytes")
            f.write(chunk)


def copy_member(tar_path, wanted, outdir):
    """Streams a gzip tar once and copies the regular-file members named in
    wanted (member name -> file name in outdir). Returns {member: path}."""
    found = {}
    with tarfile.open(tar_path, mode="r|gz") as tf:
        for m in tf:
            if m.name not in wanted:
                continue
            if not m.isfile():
                raise Fail(f"{m.name}: not a regular file")
            if m.size > MAX_MEMBER:
                raise Fail(f"{m.name}: too large")
            if m.name in found:
                raise Fail(f"{m.name}: twice in the archive")
            dst = os.path.join(outdir, wanted[m.name])
            src = tf.extractfile(m)
            with open(dst, "wb") as f:
                shutil.copyfileobj(src, f, 1 << 20)
            found[m.name] = dst
    return found


def sea_asset(exe_path, out_path, name=SEA_ASSET):
    """Copies the SEA asset after the last occurrence of name to out_path."""
    with open(exe_path, "rb") as f:
        size = os.fstat(f.fileno()).st_size
        if size == 0:
            raise Fail("executable is empty")
        with mmap.mmap(f.fileno(), 0, access=mmap.ACCESS_READ) as mm:
            i = mm.rfind(name)
            if i < 0:
                raise Fail(f"no {name.decode()} asset in the executable")
            start = i + len(name) + 8
            if start > size:
                raise Fail("asset header truncated")
            n = int.from_bytes(mm[i + len(name):start], "little")
            if n == 0 or start + n > size:
                raise Fail(f"asset length {n} does not fit the executable")
            if mm[start:start + 2] != b"\x1f\x8b":
                raise Fail("asset is not gzip")
            with open(out_path, "wb") as o:
                for off in range(start, start + n, 1 << 20):
                    o.write(mm[off:min(off + (1 << 20), start + n)])


def read_identity(files):
    """files: member name -> path. Returns (api_version, integration_id)."""
    for m in (RUNTIME_MEMBER, CLI_MAIN_MEMBER):
        if m not in files:
            raise Fail(f"{m} not in the app archive")
    with open(files[RUNTIME_MEMBER], "rb") as f:
        runtime = f.read()
    apis = sorted({m.decode() for m in API_RE.findall(runtime)})
    if len(apis) != 1:
        raise Fail(f"want exactly one X-GitHub-Api-Version in runtime.node, found {apis}")
    api = apis[0]
    api_date(api)
    native = b""
    if NATIVE_MEMBER in files:
        with open(files[NATIVE_MEMBER], "rb") as f:
            native = f.read()
    if UA_MARK not in runtime and UA_MARK not in native:
        raise Fail(f"UA template fragment {UA_MARK!r} not found: the CLI's User-Agent shape may have changed")
    with open(files[CLI_MAIN_MEMBER], "rb") as f:
        if not INTEGRATION_RE.search(f.read()):
            raise Fail(f"no string literal {INTEGRATION_ID!r} assigned in cli-main.js: "
                       "the integration id may have changed (or the bundle's shape did)")
    return api, INTEGRATION_ID


def identity_from_tarball(tarball, workdir):
    """Reads the identity out of a downloaded platform package."""
    got = copy_member(tarball, {EXE_MEMBER: "copilot.exe.bin"}, workdir)
    if EXE_MEMBER not in got:
        raise Fail(f"{EXE_MEMBER} not in the package")
    app = os.path.join(workdir, "app.tgz")
    sea_asset(got[EXE_MEMBER], app)
    os.remove(got[EXE_MEMBER])
    files = copy_member(app, {RUNTIME_MEMBER: "runtime.node.bin", NATIVE_MEMBER: "cli-native.node.bin",
                              CLI_MAIN_MEMBER: "cli-main.js.txt"}, workdir)
    return read_identity(files)


def check_forward(cand, published):
    """Neither version may go back from the published identity."""
    if not published:
        return
    pv = published.get("cli_version")
    if pv and version_tuple(cand["cli_version"]) < version_tuple(pv):
        raise Fail(f"cli_version {cand['cli_version']} is older than the published {pv}")
    pa = published.get("api_version")
    if pa and cand["api_version"] < pa:
        raise Fail(f"api_version {cand['api_version']} is older than the published {pa}")


def extract(version, workdir, published):
    version_tuple(version)
    man = get_json(f"{REGISTRY}/{PLATFORM_PKG}/{version}")
    if not isinstance(man, dict):
        raise Fail(f"{PLATFORM_PKG}@{version}: the manifest is not a JSON object")
    if man.get("version") != version:
        raise Fail(f"manifest is for {man.get('version')!r}, not {version}")
    dist = man.get("dist")
    if not isinstance(dist, dict):
        raise Fail(f"{PLATFORM_PKG}@{version}: the manifest's dist is not an object")
    url = dist.get("tarball")
    if not isinstance(url, str) or not url.startswith("https://"):
        raise Fail(f"bad tarball URL {url!r}")
    tarball = os.path.join(workdir, "package.tgz")
    download(url, tarball)
    sha = check_integrity(tarball, dist.get("integrity"))
    api, integ = identity_from_tarball(tarball, workdir)
    os.remove(tarball)
    out = {"cli_version": version, "api_version": api, "integration_id": integ, "package_sha512": sha}
    check_forward(out, published)
    return out


def load_published(path):
    if not path or not os.path.exists(path):
        return None
    try:
        with open(path, encoding="utf-8") as f:
            d = json.load(f)
    except ValueError:
        raise Fail(f"{path}: published identity is not JSON") from None
    if not isinstance(d, dict):
        raise Fail(f"{path}: published identity is not an object")
    return d


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    sub = ap.add_subparsers(dest="cmd", required=True)
    sub.add_parser("latest")
    cmp = sub.add_parser("compare")
    cmp.add_argument("a")
    cmp.add_argument("b")
    ex = sub.add_parser("extract")
    ex.add_argument("--version")
    ex.add_argument("--published", help="the published client-identity.json, if any")
    ex.add_argument("--workdir", help="scratch directory on disk (default: a temporary one)")
    a = ap.parse_args(argv)
    try:
        if a.cmd == "latest":
            print(latest())
            return 0
        if a.cmd == "compare":
            print(compare(a.a, a.b))
            return 0
        published = load_published(a.published)
        version = a.version or latest()
        if a.workdir:
            os.makedirs(a.workdir, exist_ok=True)
            out = extract(version, a.workdir, published)
        else:
            with tempfile.TemporaryDirectory(prefix="client-identity-") as d:
                out = extract(version, d, published)
        json.dump(out, sys.stdout, indent=2)
        print()
        return 0
    except Fail as e:
        print(f"client-identity: {e}", file=sys.stderr)
        return 1
    except OSError as e:  # network and disk
        print(f"client-identity: {e}", file=sys.stderr)
        return 2


if __name__ == "__main__":
    sys.exit(main())
