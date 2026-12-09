"""Tests of client_identity.py on synthetic packages: no network.

Run: python3 -m unittest discover -s scripts -p 'test_*.py'
"""

import base64
import contextlib
import datetime
import hashlib
import io
import os
import tarfile
import tempfile
import unittest

import client_identity as ci

RUNTIME = (b"\x00ELF...Ignoring invalid Auto metadata from CAPI /meta\x00X-GitHub-Api-Version2026-10-01\x00"
           b"x-github-api-version2022-11-28\x00copilot/{} (client/github/cli {} {}) term/{}\x00")
CLI_MAIN = b'var a=1;const INTEGRATION="copilot-developer-cli";\n'


def tgz(members):
    """A gzip tar of {name: bytes}."""
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w:gz") as tf:
        for name, data in members.items():
            ti = tarfile.TarInfo(name)
            ti.size = len(data)
            tf.addfile(ti, io.BytesIO(data))
    return buf.getvalue()


def sea(app, length=None):
    """A fake SEA executable: the asset name in the loader, then the asset."""
    n = len(app) if length is None else length
    return (b"\x7fELF" + os.urandom(64) + b'require("copilot.tgz")' + os.urandom(64) +
            ci.SEA_ASSET + n.to_bytes(8, "little") + app + os.urandom(32))


def package(runtime=RUNTIME, cli_main=CLI_MAIN, native=None, exe=None):
    inner = {ci.RUNTIME_MEMBER: runtime, ci.CLI_MAIN_MEMBER: cli_main, "package/index.js": b"x"}
    if native is not None:
        inner[ci.NATIVE_MEMBER] = native
    if exe is None:
        exe = sea(tgz(inner))
    return tgz({"package/package.json": b"{}", ci.EXE_MEMBER: exe})


class Extract(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.dir = self.tmp.name

    def run_pkg(self, data):
        p = os.path.join(self.dir, "package.tgz")
        with open(p, "wb") as f:
            f.write(data)
        return ci.identity_from_tarball(p, self.dir)

    def test_reads_identity(self):
        self.assertEqual(self.run_pkg(package()), ("2026-10-01", "copilot-developer-cli"))

    def test_ua_mark_in_native_module(self):
        rt = RUNTIME.replace(b") term/", b"")
        self.assertEqual(self.run_pkg(package(runtime=rt, native=b"..) term/..")), ("2026-10-01", "copilot-developer-cli"))

    def test_failures(self):
        two = RUNTIME + b"X-GitHub-Api-Version2026-11-01"
        for name, data, msg in [
            ("no API version", package(runtime=b"x-github-api-version2022-11-28 ) term/"), "exactly one"),
            ("two API versions", package(runtime=two), "exactly one"),
            ("bad date", package(runtime=RUNTIME.replace(b"2026-10-01", b"2026-02-30")), "real date"),
            ("future date", package(runtime=RUNTIME.replace(b"2026-10-01", b"2999-01-01")), "future"),
            ("no integration id", package(cli_main=b'x="copilot-other-cli"'), "integration id may have changed"),
            ("no UA mark", package(runtime=RUNTIME.replace(b") term/", b"")), "UA template"),
            ("no asset", package(exe=b"\x7fELF nothing here"), "no copilot.tgz"),
            ("asset too long", package(exe=sea(tgz({}), length=1 << 40)), "does not fit"),
            ("asset not gzip", package(exe=sea(b"PK\x03\x04 zip")), "not gzip"),
            ("no runtime", package(exe=sea(tgz({ci.CLI_MAIN_MEMBER: CLI_MAIN}))), "runtime.node not in"),
            ("no executable", tgz({"package/package.json": b"{}"}), "package/copilot not in"),
        ]:
            with self.subTest(name):
                with self.assertRaisesRegex(ci.Fail, msg):
                    self.run_pkg(data)

    def test_integration_quote_styles(self):
        for js in [b'x="copilot-developer-cli";', b"x='copilot-developer-cli';", b"x=`copilot-developer-cli`;",
                   b'{id: x = "copilot-developer-cli"}']:
            with self.subTest(js=js):
                self.assertEqual(self.run_pkg(package(cli_main=js))[1], "copilot-developer-cli")
        for js in [b'x="copilot-developer-cli\'', b"x=`copilot-developer-cli'", b'x="copilot-developer-cli-next"',
                   b'// copilot-developer-cli', b'x="xcopilot-developer-cli"']:
            with self.subTest(js=js), self.assertRaisesRegex(ci.Fail, "no string literal 'copilot-developer-cli'"):
                self.run_pkg(package(cli_main=js))

    def test_same_value_twice_is_one(self):
        rt = RUNTIME + b"X-GitHub-Api-Version2026-10-01"
        self.assertEqual(self.run_pkg(package(runtime=rt))[0], "2026-10-01")

    def test_symlink_member_refused(self):
        buf = io.BytesIO()
        with tarfile.open(fileobj=buf, mode="w:gz") as tf:
            ti = tarfile.TarInfo(ci.EXE_MEMBER)
            ti.type, ti.linkname = tarfile.SYMTYPE, "/etc/passwd"
            tf.addfile(ti)
        with self.assertRaisesRegex(ci.Fail, "not a regular file"):
            self.run_pkg(buf.getvalue())

    def test_integrity(self):
        p = os.path.join(self.dir, "t")
        with open(p, "wb") as f:
            f.write(b"hello")
        d = hashlib.sha512(b"hello").digest()
        self.assertEqual(ci.check_integrity(p, "sha512-" + base64.b64encode(d).decode()), d.hex())
        with self.assertRaisesRegex(ci.Fail, "does not match"):
            ci.check_integrity(p, "sha512-" + base64.b64encode(hashlib.sha512(b"x").digest()).decode())
        with self.assertRaisesRegex(ci.Fail, "no sha512"):
            ci.check_integrity(p, "sha1-abc")


class Checks(unittest.TestCase):
    def test_latest(self):
        self.assertEqual(ci.latest_from_tags({"latest": "1.0.123", "prerelease": "1.0.124-3"}), "1.0.123")
        self.assertEqual(ci.latest_from_tags({"latest": "1.0.0"}), "1.0.0")
        for tags in [{}, {"latest": "1.0.124-3"}, {"latest": "v1.0.1"}, {"latest": "1.0"}, {"latest": 1}, [],
                     {"latest": "1.0.0130"}, {"latest": "01.0.1"}, {"latest": "1.00.1"},
                     {"latest": "1.0.\u0661\u0662"}]:  # Arabic-Indic digits: ASCII only
            with self.subTest(tags=tags), self.assertRaises(ci.Fail):
                ci.latest_from_tags(tags)

    def test_compare(self):
        self.assertEqual(ci.compare("1.0.9", "1.0.10"), "older")
        self.assertEqual(ci.compare("1.1.0", "1.0.99"), "newer")
        self.assertEqual(ci.compare("1.0.123", "1.0.123"), "same")
        for a, b in [("1.0.0123", "1.0.1"), ("1.0.1", "v1.0.1"), ("1.0", "1.0.1")]:
            with self.subTest(a=a, b=b), self.assertRaises(ci.Fail):
                ci.compare(a, b)
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            self.assertEqual(ci.main(["compare", "1.0.122", "1.0.123"]), 0)
        self.assertEqual(out.getvalue(), "older\n")
        with contextlib.redirect_stderr(io.StringIO()):
            self.assertEqual(ci.main(["compare", "1.0.122", "junk"]), 1)

    def test_api_date(self):
        today = datetime.date(2026, 12, 9)
        self.assertEqual(ci.api_date("2026-12-11", today), datetime.date(2026, 12, 11))
        for v in ["2026-12-12", "2026-9-01", "20261001", "2026-10-01x", "", None, "2026-10-\u0660\u0661"]:
            with self.subTest(v=v), self.assertRaises(ci.Fail):
                ci.api_date(v, today)

    def test_forward_only(self):
        cand = {"cli_version": "1.0.124", "api_version": "2026-10-01"}
        ci.check_forward(cand, None)
        ci.check_forward(cand, {"cli_version": "1.0.124", "api_version": "2026-10-01"})
        ci.check_forward(cand, {"cli_version": "1.0.99", "api_version": "2026-09-21"})
        with self.assertRaisesRegex(ci.Fail, "cli_version"):
            ci.check_forward(cand, {"cli_version": "1.0.125"})
        with self.assertRaisesRegex(ci.Fail, "api_version"):
            ci.check_forward(cand, {"api_version": "2026-10-02"})


class Manifest(unittest.TestCase):
    """extract() on a manifest that is not what npm serves: a clean Fail."""

    def setUp(self):
        self.orig = ci.get_json
        self.addCleanup(setattr, ci, "get_json", self.orig)
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)

    def test_bad_manifests(self):
        for man, msg in [([], "not a JSON object"), ("1.0.123", "not a JSON object"), (None, "not a JSON object"),
                         ({"version": "1.0.122"}, "manifest is for"), ({"version": "1.0.123", "dist": []}, "dist is not an object"),
                         ({"version": "1.0.123", "dist": {"tarball": "http://x"}}, "bad tarball URL")]:
            ci.get_json = lambda url, man=man: man
            with self.subTest(man=man), self.assertRaisesRegex(ci.Fail, msg):
                ci.extract("1.0.123", self.tmp.name, None)

    def test_main_reports_cleanly(self):
        ci.get_json = lambda url: ["not", "an", "object"]
        err = io.StringIO()
        with contextlib.redirect_stderr(err):
            self.assertEqual(ci.main(["extract", "--version", "1.0.123", "--workdir", self.tmp.name]), 1)
        self.assertIn("not a JSON object", err.getvalue())
        self.assertNotIn("Traceback", err.getvalue())


if __name__ == "__main__":
    unittest.main()
