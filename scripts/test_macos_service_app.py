import importlib.util
from pathlib import Path
import plistlib
import subprocess
import tempfile
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location('service_app', Path(__file__).with_name('build-macos-service-app.py'))
module = importlib.util.module_from_spec(spec)
spec.loader.exec_module(module)


class ServiceAppTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name)
        self.binary = self.root / 'webcode'
        self.binary.write_bytes(b'verified-test-executable')
        self.digest = module.sha(self.binary)
        self.out = self.root / 'Webcode.app'
        self.commands = []
        self.platform = patch.object(module.sys, 'platform', 'darwin')
        self.platform.start()
        self.addCleanup(self.platform.stop)

    def runner(self, args, **kwargs):
        self.commands.append(args)
        return subprocess.CompletedProcess(args, 0, '0.2.3-dev\n' if args[-1] == 'version' else '', '')

    def build(self, **kwargs):
        return module.build(self.binary, self.out, kwargs.get('digest', self.digest), '0.2.3-dev', runner=self.runner)

    def test_real_app_layout_copies_binary_and_binds_identity(self):
        report = self.build()
        info = plistlib.loads((self.out / 'Contents/Info.plist').read_bytes())
        self.assertEqual(info['CFBundleIdentifier'], 'dev.webcode.host')
        self.assertEqual(info['CFBundlePackageType'], 'APPL')
        self.assertEqual(info['CFBundleExecutable'], 'webcode')
        target = self.out / 'Contents/MacOS/webcode'
        self.assertTrue(target.is_file())
        self.assertFalse(target.is_symlink())
        self.assertEqual(module.sha(target), self.digest)
        self.assertEqual(module.sha(self.binary), self.digest)
        self.assertFalse(report['services_changed'])
        self.assertFalse(report['permissions_granted'])
        self.assertTrue(any('--identifier' in args for args in self.commands))
        self.assertFalse(any('launchctl' in str(args) or 'tccutil' in str(args) for args in self.commands))

    def test_existing_bundle_is_never_overwritten(self):
        self.out.mkdir()
        with self.assertRaises(FileExistsError):
            self.build()
        self.assertEqual(self.commands, [])

    def test_checksum_mismatch_refuses_before_creating_app(self):
        with self.assertRaises(ValueError):
            self.build(digest='0' * 64)
        self.assertFalse(self.out.exists())

    def test_binary_symlink_is_not_adopted(self):
        original = self.binary
        self.binary = self.root / 'link'
        self.binary.symlink_to(original)
        with self.assertRaises(ValueError):
            self.build()
        self.assertFalse(self.out.exists())

    def test_non_app_destination_refused(self):
        self.out = self.root / 'not-an-app'
        with self.assertRaises(ValueError):
            self.build()
        self.assertFalse(self.out.exists())

    def test_signing_failure_is_not_success(self):
        def fail_sign(args, **kwargs):
            if '--sign' in args:
                raise subprocess.CalledProcessError(1, args)
            return self.runner(args, **kwargs)
        with self.assertRaises(subprocess.CalledProcessError):
            module.build(self.binary, self.out, self.digest, '0.2.3-dev', runner=fail_sign)
        self.assertEqual(module.sha(self.binary), self.digest)

    def test_version_checked_before_app_created(self):
        def wrong_version(args, **kwargs):
            return subprocess.CompletedProcess(args, 0, 'unexpected-version', '')
        with self.assertRaises(ValueError):
            module.build(self.binary, self.out, self.digest, '0.2.3-dev', runner=wrong_version)
        self.assertFalse(self.out.exists())


if __name__ == '__main__':
    unittest.main()
