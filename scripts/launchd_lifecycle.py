"""Bounded launchd service transitions for app-only updates.

A bootout reply is not a readiness signal for the replacement. Confirm removal
of the job, termination of the previously observed process, and release of its
listener before loading the new unit. Never kill an unrelated listener, change
an approval, or treat an inspection failure as proof that the job is absent.
"""
import os
import re
import socket
import subprocess
import time


def command(args):
    return subprocess.run(args, capture_output=True, text=True, timeout=15)


def inspect(target, runner=command):
    result = runner(['/bin/launchctl', 'print', target])
    if result.returncode == 113:
        return None
    if result.returncode:
        raise RuntimeError('Cannot inspect service ' + target + ': ' + result.stderr[:600])
    def field(name):
        match = re.search(r'^\s*' + re.escape(name) + r' = (.+)$', result.stdout, re.M)
        return match.group(1).strip() if match else None
    pid = field('pid')
    return {'pid': int(pid) if pid and pid.isdigit() else None,
            'program': field('program'), 'state': field('state')}


def process_remains(before, runner=command):
    if not before or not before.get('pid'):
        return False
    result = runner(['/bin/ps', '-p', str(before['pid']), '-o', 'stat=', '-o', 'comm='])
    if result.returncode == 1 and not result.stdout.strip():
        return False
    if result.returncode:
        raise RuntimeError('Cannot verify old process termination')
    fields = result.stdout.strip().split(None, 1)
    if len(fields) != 2:
        raise RuntimeError('Unrecognised process status')
    state, program = fields
    if state.startswith('Z'):
        return False
    # A reused PID owned by another executable is not our process. Never signal it.
    return before.get('program') is None or program == before['program']


def listener_open(address):
    try:
        with socket.create_connection(address, timeout=.2):
            return True
    except ConnectionRefusedError:
        return False
    except OSError as error:
        raise RuntimeError('Cannot establish listener shutdown: ' + str(error)) from error


def stop_and_wait(target, address=None, timeout=20, runner=command,
                  clock=time.monotonic, sleep=time.sleep, probe=listener_open):
    before = inspect(target, runner)
    started = clock()
    if before is not None:
        result = runner(['/bin/launchctl', 'bootout', target])
        if result.returncode:
            raise RuntimeError('Service unload failed: ' + result.stderr[:600])
    deadline = started + timeout
    while True:
        removed = inspect(target, runner) is None
        exited = not process_remains(before, runner)
        free = address is None or not probe(address)
        if removed and exited and free:
            return {'previous': before, 'service_removed': True,
                    'old_process_exited': True, 'listener_released': free,
                    'wait_ms': round((clock()-started)*1000)}
        if clock() >= deadline:
            raise RuntimeError('Service did not fully stop: removed=%s exited=%s listener_free=%s' % (removed, exited, free))
        sleep(.1)


def load(domain, plist, runner=command):
    result = runner(['/bin/launchctl', 'bootstrap', domain, str(plist)])
    if result.returncode:
        # No blind bootstrap retry, approval change, or fallback execution route.
        raise RuntimeError('Service load failed (exit %s): %s' % (result.returncode, result.stderr[:1000]))
