#!/usr/bin/env python3
"""Adopt the verified existing OAuth listener into its persistent LaunchAgent.

Does not update OAuth code, issue credentials, alter auth state, or restart MCP /
tunnel. Records a recovery copy, verifies managed recovery and metadata identity.
"""
import argparse
import datetime
import hashlib
import json
import os
from pathlib import Path
import plistlib
import re
import signal
import subprocess
import sys
import tempfile
import time
import urllib.request
from urllib.parse import urlsplit


def run(args, check=True):
    return subprocess.run(args, capture_output=True, text=True, timeout=15, check=check)


def sha(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def atomic(path, data):
    fd, name = tempfile.mkstemp(prefix='.reconcile-', dir=str(path.parent))
    try:
        with os.fdopen(fd, 'wb') as output:
            os.fchmod(output.fileno(), 0o600)
            output.write(data)
            output.flush()
            os.fsync(output.fileno())
        os.replace(name, path)
    finally:
        if os.path.exists(name):
            os.unlink(name)


def listener(port):
    r = run(['/usr/sbin/lsof', '-nP', '-iTCP:' + str(port), '-sTCP:LISTEN', '-t'], False)
    if r.returncode not in (0, 1) or (r.returncode == 1 and r.stderr.strip()):
        raise RuntimeError('Unable to inspect OAuth listener ownership')
    pids = sorted(set(int(p) for p in r.stdout.split()))
    if len(pids) > 1:
        raise RuntimeError('More than one listener; manual inspection required')
    if not pids:
        return None
    pid = pids[0]
    result = run(['/bin/ps', '-p', str(pid), '-o', 'uid=,comm='])
    uid, program = result.stdout.strip().split(None, 1)
    if int(uid) != os.getuid():
        raise RuntimeError('Listener belongs to a different user')
    return {'pid': pid, 'program': program}


def managed(target):
    r = run(['launchctl', 'print', target], False)
    if r.returncode:
        return None
    pid = re.search(r'^\s*pid = (\d+)\s*$', r.stdout, re.M)
    program = re.search(r'^\s*program = (.+)$', r.stdout, re.M)
    return {'pid': int(pid.group(1)) if pid else None,
            'program': program.group(1).strip() if program else None}


def discovery(profile):
    request = urllib.request.Request('http://' + profile['issuer_listen'] + '/.well-known/oauth-authorization-server',
                                     headers={'Host': urlsplit(profile['issuer_url']).netloc})
    with urllib.request.urlopen(request, timeout=3) as response:
        data = json.load(response)
    issuer = profile['issuer_url']
    if data.get('issuer') != issuer or data.get('token_endpoint') != issuer + '/oauth/token' or data.get('code_challenge_methods_supported') != ['S256']:
        raise RuntimeError('Unexpected OAuth discovery response')
    return {'issuer': data['issuer'], 'token_endpoint': data['token_endpoint'], 'pkce': data['code_challenge_methods_supported']}


def wait_ready(target, port, binary, profile, previous_pid=None):
    deadline = time.monotonic() + 40
    last = 'not ready'
    while time.monotonic() < deadline:
        try:
            unit = managed(target)
            actual = listener(port)
            if unit and actual and unit == actual and actual['program'] == str(binary) and actual['pid'] != previous_pid:
                return {**actual, 'discovery': discovery(profile)}
            last = 'LaunchAgent and actual listener have not converged'
        except (OSError, ValueError, RuntimeError, subprocess.SubprocessError) as error:
            last = str(error)
        time.sleep(0.4)
    raise RuntimeError(last)


def stop_exact(port, expected):
    if listener(port) != expected:
        raise RuntimeError('Listener changed; refusing to stop an unrelated process')
    os.kill(expected['pid'], signal.SIGTERM)
    deadline = time.monotonic() + 10
    while time.monotonic() < deadline:
        if listener(port) is None:
            return
        time.sleep(0.2)
    raise RuntimeError('Existing listener did not stop gracefully')


def reconcile(root):
    if sys.platform != 'darwin' or not root.is_absolute():
        raise RuntimeError('Requires macOS and an absolute installation directory')
    state = json.loads((root / 'installation.json').read_text())
    profile = state['profile']
    if profile['directory'] != str(root) or profile['name'] != 'public':
        raise RuntimeError('Unexpected installation identity')
    port = int(profile['issuer_listen'].rsplit(':', 1)[1])
    label = 'dev.webcode.public.issuer'
    domain = 'gui/' + str(os.getuid())
    target = domain + '/' + label
    agents = Path.home() / 'Library/LaunchAgents'
    plist = agents / (label + '.plist')
    prior = plist.read_bytes()
    unit = plistlib.loads(prior)
    if unit['Label'] != label:
        raise RuntimeError('Unexpected LaunchAgent')
    actual = listener(port)
    if not actual:
        raise RuntimeError('No healthy existing listener to adopt')
    binary = Path(actual['program'])
    if binary.name != 'webcode-auth' or binary.parent.parent != root / 'auth-releases':
        raise RuntimeError('Listener is not an installed OAuth companion')
    run(['codesign', '--verify', '--strict', str(binary)])
    discovery(profile)
    expected_args = [str(binary), 'serve', '--state', str(root/'issuer/oauth'), '--key', str(root/'issuer/signing.key'), '--jwks', str(root/'issuer/jwks.json'), '--issuer', profile['issuer_url'], '--resource', profile['public_url']+'/mcp', '--listen', profile['issuer_listen']]
    # Existing manifest arguments must identify the same state, keys and audience.
    if unit.get('ProgramArguments', [])[1:] != expected_args[1:]:
        raise RuntimeError('Existing LaunchAgent arguments do not match the live installation')
    protected_paths = [root/'server.json', root/'installation.json', root/'current-release', root/'tunnel.token', root/'issuer/signing.key', root/'issuer/jwks.json', root/'issuer/oauth/owner-password.txt', agents/'dev.webcode.public.app.plist', agents/'dev.webcode.public.tunnel.plist']
    protected = {str(p): sha(p) for p in protected_paths}
    services = {name: managed(domain+'/dev.webcode.public.'+name) for name in ['app','tunnel']}
    lock = root/'install.lock'
    lock.mkdir(mode=0o700)
    stamp = datetime.datetime.now(datetime.timezone.utc).strftime('%Y%m%dT%H%M%SZ')
    recovery = root/'recovery'/('oauth-supervised-'+stamp)
    recovery.mkdir(mode=0o700)
    atomic(recovery/'issuer-before.plist', prior)
    record_path = root/'auth-runtime.json'
    if record_path.exists():
        atomic(recovery/'auth-runtime-before.json', record_path.read_bytes())
    result = {'status':'preparing', 'recovery':str(recovery), 'before':actual, 'binary':str(binary), 'binary_sha256':sha(binary), 'label':label}
    changed = False
    try:
        unit['ProgramArguments'] = expected_args
        unit.pop('Program', None)
        unit.pop('Disabled', None)
        unit['RunAtLoad'] = True
        unit['KeepAlive'] = True
        unit['ThrottleInterval'] = 3
        unit['WorkingDirectory'] = str(root)
        unit['StandardOutPath'] = str(root/'logs/oauth.stdout.log')
        unit['StandardErrorPath'] = str(root/'logs/oauth.stderr.log')
        atomic(plist, plistlib.dumps(unit))
        changed = True
        run(['launchctl','enable',target])
        if managed(target):
            run(['launchctl','bootout',target])
            if listener(port):
                stop_exact(port, actual)
        else:
            stop_exact(port, actual)
        run(['launchctl','bootstrap',domain,str(plist)])
        first = wait_ready(target,port,binary,profile,actual['pid'])
        print(json.dumps({'phase':'managed_listener_verified','pid':first['pid'],'binary':str(binary)}),flush=True)
        # SIGTERM only the identified service process. Do not call kickstart:
        # the test must prove KeepAlive itself performs the replacement.
        if listener(port) != {'pid':first['pid'],'program':str(binary)}:
            raise RuntimeError('Listener changed before recovery test')
        os.kill(first['pid'], signal.SIGTERM)
        after = wait_ready(target,port,binary,profile,first['pid'])
        if any(sha(Path(p)) != value for p,value in protected.items()):
            raise RuntimeError('Protected installation data changed during reconciliation')
        if any(managed(domain+'/dev.webcode.public.'+name) != value for name,value in services.items()):
            raise RuntimeError('An unrelated service changed during reconciliation')
        result.update({'status':'managed_and_automatic_recovery_verified','after':after,'recovery_test_previous_pid':first['pid'],'run_at_load':True,'keep_alive':True,'configuration_and_process_match':True,'protected_files_unchanged':True,'app_and_tunnel_unchanged':True,'machine_reboot_tested':False,'login_session_required':True})
        record = {'schema':1,'binary':str(binary),'binary_sha256':sha(binary),'label':label,'issuer':profile['issuer_url'],'resource':profile['public_url']+'/mcp','state_directory':str(root/'issuer/oauth'),'owner_password_file':str(root/'issuer/oauth/owner-password.txt'),'recovery':str(recovery),'status':result['status'],'managed_pid':after['pid'],'source_head':None,'source_note':'Adopted exact existing healthy immutable binary; no source provenance inferred','updated':stamp}
        atomic(record_path,(json.dumps(record,indent=2)+'\n').encode())
        atomic(recovery/'verification.json',(json.dumps(result,indent=2)+'\n').encode())
        print(json.dumps(result,indent=2),flush=True)
    except BaseException as error:
        result.update({'status':'failed','error':str(error)})
        # Do not restore the mismatched old plist. Keep the known healthy binary
        # as the recovery target and report whether it is now supervised.
        if changed:
            try:
                if not managed(target):
                    if listener(port) is None:
                        run(['launchctl','bootstrap',domain,str(plist)])
                result['recovery_listener'] = wait_ready(target,port,binary,profile)
            except BaseException as recovery_error:
                result['recovery_error'] = str(recovery_error)
        atomic(recovery/'verification.json',(json.dumps(result,indent=2)+'\n').encode())
        print(json.dumps(result,indent=2),flush=True)
        raise
    finally:
        lock.rmdir()


if __name__ == '__main__':
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--install',required=True)
    reconcile(Path(parser.parse_args().install))
