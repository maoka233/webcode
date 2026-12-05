import json
from pathlib import Path
import tarfile
import tempfile
import unittest
from unittest.mock import patch
import zipfile

import build_bundles as bundles


class BundleTests(unittest.TestCase):
    def test_archives_use_exact_allowlist_and_modes(self):
        for target in ("linux/amd64", "windows/amd64"):
            with self.subTest(target=target), tempfile.TemporaryDirectory() as temp:
                root = Path(temp)
                # Deliberately put sensitive-looking siblings next to the archive.
                (root / "ca.key").write_text("NEVER_INCLUDE_THIS_PRIVATE_MATERIAL")
                (root / "state.db").write_bytes(b"PRIVATE_STATE")
                archive = root / ("bundle.zip" if target.startswith("windows") else "bundle.tar.gz")
                manifest = {"target": target, "native_validation": "not-run"}
                checksum = bundles.archive(archive, "bundle", b"fake executable", b"instructions", manifest, None)
                self.assertEqual(checksum, bundles.sha(archive.read_bytes()))
                exe = "webcode.exe" if target.startswith("windows") else "webcode"
                expected = {f"bundle/{exe}", "bundle/QUICKSTART.md", "bundle/manifest.json"}
                if target.startswith("windows"):
                    with zipfile.ZipFile(archive) as z:
                        self.assertEqual(set(z.namelist()), expected)
                        self.assertEqual(z.read(f"bundle/{exe}"), b"fake executable")
                        self.assertEqual(json.loads(z.read("bundle/manifest.json")), manifest)
                else:
                    with tarfile.open(archive) as t:
                        self.assertEqual(set(t.getnames()), expected)
                        self.assertEqual(t.getmember(f"bundle/{exe}").mode, 0o755)
                        self.assertEqual(t.extractfile(f"bundle/{exe}").read(), b"fake executable")
                previous = archive.read_bytes()
                with self.assertRaises(FileExistsError):
                    bundles.archive(archive, "bundle", b"replacement", b"new", manifest, None)
                self.assertEqual(archive.read_bytes(), previous)

    def test_only_public_report_is_added(self):
        with tempfile.TemporaryDirectory() as temp:
            destination = Path(temp) / "bundle.tar.gz"
            report = {"status": "passed", "scope": "native-local", "steps": []}
            bundles.archive(destination, "bundle", b"executable", b"readme", {"target": "linux/amd64"}, report)
            with tarfile.open(destination) as t:
                self.assertEqual(len(t.getmembers()), 4)
                self.assertEqual(json.loads(t.extractfile("bundle/native-report.json").read()), report)

    def test_native_evidence_must_match_the_exact_executable(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            exe = root / "webcode"
            exe.write_bytes(b"actual executable")
            good = {"status": "passed", "os": "linux", "arch": "amd64",
                    "executable_sha256": bundles.sha(exe.read_bytes()),
                    "steps": [{"passed": True} for _ in range(15)]}
            with patch.object(bundles, "command", return_value=json.dumps(good).encode()):
                self.assertEqual(bundles.native_report(exe, root / "report", "linux/amd64"), good)
            for field, value in (("status", "failed"), ("arch", "arm64"), ("os", "darwin"),
                                 ("executable_sha256", "wrong"), ("steps", [{"passed": True}])):
                with self.subTest(field=field):
                    bad = dict(good, **{field: value})
                    with patch.object(bundles, "command", return_value=json.dumps(bad).encode()):
                        with self.assertRaises(RuntimeError):
                            bundles.native_report(exe, root / "report", "linux/amd64")


if __name__ == "__main__":
    unittest.main()
