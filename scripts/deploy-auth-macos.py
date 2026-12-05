#!/usr/bin/env python3
"""Replace only the installed webcode issuer with the OAuth companion.
No Cloudflare/DNS/MCP-node changes, no credential output, immutable binaries,
backed-up LaunchAgent and automatic rollback on a failed local startup.
"""
import argparse
import datetime
import hashlib
import json
import os
from pathlib import Path
import plistlib
import shutil
import subprocess
import sys
import time
import urllib.request
import urllib.parse


def sha(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def atomic(path, data):
    temporary = path.with_name(path.name + '.oauth-pending')
    fd = os.open(str(temporary), os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    try:
        with os.fdopen(fd, 'wb') as output:
            output.write(data)
            output.flush()
            os.fsync(output.fileno())
        os.replace(temporary, path)
    finally:
        if temporary.exists():
            temporary.unlink()


def listener_pids(port):
    r = subprocess.run(['/usr/sbin/lsof', '-nP', '-iTCP:' + str(port), '-sTCP:LISTEN', '-t'], capture_output=True, text=True, timeout=5)
    if r.returncode not in (0, 1) or (r.returncode == 1 and r.stderr.strip()):
        raise RuntimeError('Unable to inspect OAuth listener ownership')
    return set(int(value) for value in r.stdout.split())


def supervised_pid(target, port, binary):
    import re
    r = subprocess.run(['launchctl', 'print', target], capture_output=True, text=True, timeout=5)
    if r.returncode != 0:
        return None
    pid = re.search(r'^\s*pid = (\d+)\s*$', r.stdout, re.M)
    program = re.search(r'^\s*program = (.+)$', r.stdout, re.M)
    if not pid or not program or program.group(1).strip() != str(binary):
        return None
    value = int(pid.group(1))
    return value if listener_pids(port) == {value} else None


def preflight_supervision(target, port, prior_binary):
    if listener_pids(port) and supervised_pid(target, port, prior_binary) is None:
        raise RuntimeError('Existing OAuth listener is not the configured LaunchAgent; run scripts/reconcile-auth-macos.py before deploying')


def main():
    p = argparse.ArgumentParser()
    p.add_argument('--install', required=True)
    p.add_argument('--binary', required=True)
    p.add_argument('--source-head', required=True)
    args = p.parse_args()
    if sys.platform != 'darwin':
        raise RuntimeError('This installer is for macOS only')
    root = Path(args.install)
    binary = Path(args.binary)
    if not root.is_absolute() or not binary.is_absolute():
        raise RuntimeError('Absolute paths required')
    state = json.loads((root / 'installation.json').read_text())
    profile = state['profile']
    if profile['directory'] != str(root) or profile['name'] != 'public':
        raise RuntimeError('Unexpected installation binding')
    issuer = profile['issuer_url']
    host = urllib.parse.urlparse(issuer).netloc
    if urllib.parse.urlparse(issuer).scheme != 'https':
        raise RuntimeError('HTTPS issuer required')
    label = 'dev.webcode.public.issuer'
    agents = Path.home() / 'Library' / 'LaunchAgents'
    plist = agents / (label + '.plist')
    prior = plist.read_bytes()
    unit = plistlib.loads(prior)
    if unit['Label'] != label:
        raise RuntimeError('Wrong LaunchAgent')
    preserved = [root / 'server.json', root / 'installation.json', root / 'current-release', root / 'tunnel.token', root / 'issuer' / 'signing.key', root / 'issuer' / 'jwks.json', agents / 'dev.webcode.public.app.plist', agents / 'dev.webcode.public.tunnel.plist']
    hashes = {str(f): sha(f) for f in preserved}
    port = int(profile['issuer_listen'].rsplit(':', 1)[1])
    target = 'gui/' + str(os.getuid()) + '/' + label
    prior_binary = unit.get('Program', unit['ProgramArguments'][0])
    preflight_supervision(target, port, prior_binary)
    lock = root / 'install.lock'
    lock.mkdir(mode=0o700)
    changed = False
    recovery = None
    domain = 'gui/' + str(os.getuid())
    target = domain + '/' + label
    try:
        stamp = datetime.datetime.now(datetime.timezone.utc).strftime('%Y%m%dT%H%M%SZ')
        recovery = root / 'recovery' / ('oauth-' + stamp)
        recovery.mkdir(parents=True, mode=0o700)
        (recovery / 'issuer-before.plist').write_bytes(prior)
        os.chmod(recovery / 'issuer-before.plist', 0o600)
        previous_status = subprocess.run(['launchctl', 'print', target], capture_output=True, text=True, timeout=10)
        (recovery / 'issuer-before-status.txt').write_text(previous_status.stdout)
        revision = sha(binary)
        release = root / 'auth-releases' / revision
        release.mkdir(parents=True, mode=0o700, exist_ok=True)
        installed = release / 'webcode-auth'
        if installed.exists():
            if sha(installed) != revision:
                raise RuntimeError('Existing immutable binary mismatch')
        else:
            shutil.copyfile(binary, installed)
            os.chmod(installed, 0o700)
        subprocess.run(['codesign', '--verify', '--strict', str(installed)], check=True, capture_output=True, timeout=20)
        oauth_state = root / 'issuer' / 'oauth'
        setup = subprocess.run([str(installed), 'init-owner', '--state', str(oauth_state)], check=True, capture_output=True, text=True, timeout=20)
        # CLI emits paths only, never the credential itself.
        owner_path = json.loads(setup.stdout)['owner_password_file']
        unit['ProgramArguments'] = [str(installed), 'serve', '--state', str(oauth_state), '--key', str(root / 'issuer' / 'signing.key'), '--jwks', str(root / 'issuer' / 'jwks.json'), '--issuer', issuer, '--resource', profile['public_url'] + '/mcp', '--listen', profile['issuer_listen']]
        unit.pop('Program', None)
        unit['RunAtLoad'] = True
        unit['KeepAlive'] = True
        atomic(plist, plistlib.dumps(unit))
        changed = True
        stopped = subprocess.run(['launchctl', 'bootout', target], capture_output=True, timeout=15)
        if stopped.returncode != 0:
            still = subprocess.run(['launchctl', 'print', target], capture_output=True, timeout=10)
            if still.returncode == 0:
                raise RuntimeError('Could not stop existing issuer')
        subprocess.run(['launchctl', 'bootstrap', domain, str(plist)], check=True, capture_output=True, timeout=20)
        ready = False
        managed_pid = None
        for _ in range(60):
            try:
                req = urllib.request.Request('http://' + profile['issuer_listen'] + '/.well-known/oauth-authorization-server', headers={'Host': host})
                with urllib.request.urlopen(req, timeout=2) as response:
                    meta = json.load(response)
                if meta.get('issuer') == issuer and meta.get('token_endpoint') == issuer + '/oauth/token' and meta.get('code_challenge_methods_supported') == ['S256']:
                    managed_pid = supervised_pid(target, port, installed)
                    if managed_pid is not None:
                        ready = True
                        break
            except (OSError, ValueError, RuntimeError, subprocess.SubprocessError):
                pass
            time.sleep(0.5)
        if not ready:
            raise RuntimeError('New OAuth issuer did not pass discovery plus LaunchAgent/listener identity checks')
        if any(sha(Path(f)) != expected for f, expected in hashes.items()):
            raise RuntimeError('A protected installation file unexpectedly changed')
        runtime = {'schema': 1, 'binary': str(installed), 'binary_sha256': revision, 'source_head': args.source_head, 'issuer': issuer, 'resource': profile['public_url'] + '/mcp', 'label': label, 'state_directory': str(oauth_state), 'owner_password_file': owner_path, 'recovery': str(recovery), 'changed_services': [label], 'protected_files_unchanged': True, 'status': 'managed_listener_and_discovery_verified', 'managed_pid': managed_pid, 'run_at_load': True, 'keep_alive': True, 'public_oauth_flow_verified': False}
        body = (json.dumps(runtime, indent=2) + '\n').encode()
        atomic(root / 'auth-runtime.json', body)
        atomic(recovery / 'activation.json', body)
        print(json.dumps(runtime, indent=2))
    except BaseException:
        if changed:
            subprocess.run(['launchctl', 'bootout', target], capture_output=True, timeout=15)
            atomic(plist, prior)
            restored = subprocess.run(['launchctl', 'bootstrap', domain, str(plist)], capture_output=True, timeout=20)
            if recovery:
                (recovery / 'rollback.json').write_text(json.dumps({'issuer_plist_restored': True, 'bootstrap_exit': restored.returncode}))
        raise
    finally:
        lock.rmdir()


if __name__ == '__main__':
    main()
