#!/usr/bin/env python3
"""Register the existing Peekaboo GUI app for login startup, without changing
its permissions or restarting it. The hook launches through LaunchServices in
the background. It is not a privileged pre-login daemon or a crash supervisor.
"""
import argparse
import json
import os
from pathlib import Path
import plistlib
import subprocess
import sys


def unit(app):
    app = Path(app)
    if not app.is_absolute() or app.suffix != '.app':
        raise ValueError('An absolute existing Peekaboo.app path is required')
    info = plistlib.loads((app / 'Contents/Info.plist').read_bytes())
    executable = app / 'Contents/MacOS' / info['CFBundleExecutable']
    if not executable.is_file() or not os.access(executable, os.X_OK):
        raise ValueError('GUI executable unavailable')
    return {'Label': 'dev.webcode.peekaboo.login',
            'ProgramArguments': ['/usr/bin/open', '-g', '-j', str(app), '--args', '--background-bridge-host'],
            'RunAtLoad': True, 'KeepAlive': False,
            'LimitLoadToSessionType': 'Aqua'}


def install(app):
    if sys.platform != 'darwin':
        raise RuntimeError('macOS required')
    config = unit(app)
    path = Path.home() / 'Library/LaunchAgents' / (config['Label'] + '.plist')
    if path.exists():
        raise FileExistsError('Existing startup configuration must be inspected before replacement')
    with path.open('xb') as output:
        output.write(plistlib.dumps(config))
    os.chmod(path, 0o600)
    target = 'gui/' + str(os.getuid())
    result = subprocess.run(['/bin/launchctl', 'bootstrap', target, str(path)],
                            capture_output=True, text=True, timeout=20)
    if result.returncode:
        raise RuntimeError('Login hook failed to load: ' + result.stderr[:600])
    return {'label': config['Label'], 'plist': str(path), 'app': str(app),
            'run_at_login': True, 'permissions_changed': False,
            'machine_reboot_tested': False, 'crash_supervisor': False}


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--app', required=True)
    args = parser.parse_args()
    print(json.dumps(install(args.app), indent=2))
