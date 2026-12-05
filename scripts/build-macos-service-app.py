#!/usr/bin/env python3
"""Package an existing verified webcode executable as a genuine macOS app.

Build-only: never loads a service or grants privacy permissions. The background
service remains launchd-managed, with its existing arguments/config outside the
signed bundle. A bundle is not a shell wrapper around an external executable.
"""
import argparse
import hashlib
import json
import os
from pathlib import Path
import plistlib
import re
import shutil
import subprocess
import sys

BUNDLE_ID = 'dev.webcode.host'


def sha(path):
    with Path(path).open('rb') as source:
        digest = hashlib.sha256()
        for part in iter(lambda: source.read(1024 * 1024), b''):
            digest.update(part)
    return digest.hexdigest()


def bundle_info(version):
    match = re.fullmatch(r'(\d+)\.(\d+)\.(\d+)(?:[-+][A-Za-z0-9.-]+)?', version)
    if not match:
        raise ValueError('Expected a semantic application version')
    numeric = '.'.join(match.groups())
    return {
        'CFBundleIdentifier': BUNDLE_ID,
        'CFBundleName': 'Webcode',
        'CFBundleDisplayName': 'Webcode',
        'CFBundleExecutable': 'webcode',
        'CFBundlePackageType': 'APPL',
        'CFBundleVersion': numeric,
        'CFBundleShortVersionString': numeric,
        'LSMinimumSystemVersion': '14.0',
        'LSUIElement': True,
        'NSHighResolutionCapable': True,
    }


def build(binary, output, expected_sha256, version, identity='-', runner=subprocess.run):
    binary, output = Path(binary), Path(output)
    if sys.platform != 'darwin':
        raise RuntimeError('Native macOS is required to sign and validate this app')
    if not binary.is_absolute() or not output.is_absolute():
        raise ValueError('Absolute binary and output paths required')
    if output.suffix != '.app':
        raise ValueError('Output must be a new .app bundle')
    if output.exists() or output.is_symlink():
        raise FileExistsError('Never overwrite an installed or previously signed app bundle')
    if binary.is_symlink() or not binary.is_file():
        raise ValueError('Source must be a real executable file, not a symlink')
    if not re.fullmatch(r'[0-9a-f]{64}', expected_sha256) or sha(binary) != expected_sha256:
        raise ValueError('Source binary differs from the verified executable')
    info = bundle_info(version)
    result = runner([str(binary), 'version'], check=True, capture_output=True, text=True, timeout=20)
    if result.stdout.strip() != version:
        raise ValueError('Source executable version mismatch')
    output.mkdir(mode=0o755)
    macos = output / 'Contents' / 'MacOS'
    macos.mkdir(parents=True, mode=0o755)
    installed = macos / 'webcode'
    shutil.copyfile(binary, installed)
    os.chmod(installed, 0o755)
    if sha(installed) != expected_sha256:
        raise RuntimeError('Executable copy verification failed')
    (output / 'Contents' / 'Info.plist').write_bytes(plistlib.dumps(info, sort_keys=True))
    # Signing binds Info.plist and the bundle's explicit identifier. It changes
    # the copied executable's signature bytes; never claim its SHA is unchanged.
    runner(['/usr/bin/codesign', '--force', '--sign', identity, '--identifier', BUNDLE_ID,
            '--timestamp=none', str(output)], check=True, capture_output=True, text=True, timeout=30)
    runner(['/usr/bin/codesign', '--verify', '--strict', str(output)],
           check=True, capture_output=True, text=True, timeout=20)
    result = runner([str(installed), 'version'], check=True, capture_output=True, text=True, timeout=20)
    if result.stdout.strip() != version:
        raise RuntimeError('Bundled executable no longer reports the expected version')
    return {'bundle': str(output), 'bundle_id': BUNDLE_ID, 'binary': str(installed),
            'version': version, 'source_binary_sha256': expected_sha256,
            'binary_sha256': sha(installed), 'signing_identity': identity,
            'services_changed': False, 'permissions_granted': False,
            'note': 'Ad-hoc signing is local development identity, not notarization or proof of permission persistence across upgrades.'}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--binary', required=True)
    parser.add_argument('--output', required=True)
    parser.add_argument('--expected-sha256', required=True)
    parser.add_argument('--version', required=True)
    parser.add_argument('--sign-identity', default=os.environ.get('WEBCODE_SIGN_IDENTITY', '-'))
    args = parser.parse_args()
    print(json.dumps(build(args.binary, args.output, args.expected_sha256, args.version, args.sign_identity), indent=2))


if __name__ == '__main__':
    main()
