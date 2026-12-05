import subprocess
import unittest
from unittest.mock import patch

import launchd_lifecycle as lifecycle


def result(code=0, output='', error=''):
    return subprocess.CompletedProcess([], code, output, error)


class LifecycleTests(unittest.TestCase):
    def test_inspection_failure_is_not_absence(self):
        with self.assertRaisesRegex(RuntimeError, 'Cannot inspect'):
            lifecycle.inspect('gui/501/test', lambda _: result(5, error='I/O'))

    def test_missing_service_is_explicit(self):
        self.assertIsNone(lifecycle.inspect('gui/501/test', lambda _: result(113)))

    def test_process_must_exit_and_port_must_close(self):
        ticks = [0.0]
        calls = []
        def run(args):
            calls.append(args)
            if args[0] == '/bin/ps':
                return result(0, 'S /test/webcode\n') if ticks[0] < .2 else result(1)
            if args[1] == 'bootout':
                return result()
            if len(calls) == 1 or ticks[0] < .1:
                return result(0, 'state = running\nprogram = /test/webcode\npid = 12\n')
            return result(113)
        report = lifecycle.stop_and_wait('gui/501/test', ('127.0.0.1', 9999),
            runner=run, clock=lambda: ticks[0], sleep=lambda n: ticks.__setitem__(0, ticks[0]+n),
            probe=lambda _: ticks[0] < .3)
        self.assertGreaterEqual(report['wait_ms'], 300)
        self.assertTrue(report['old_process_exited'])
        self.assertEqual(sum(a[1] == 'bootout' for a in calls), 1)
        self.assertFalse(any('bootstrap' in a for a in calls))

    def test_timeout_does_not_launch_or_kill(self):
        ticks = [0.0]
        calls = []
        def run(args):
            calls.append(args)
            if args[1] == 'bootout': return result()
            if args[0] == '/bin/ps': return result(0, 'S /test/webcode')
            return result(0, 'state = running\nprogram = /test/webcode\npid = 12')
        with self.assertRaisesRegex(RuntimeError, 'did not fully stop'):
            lifecycle.stop_and_wait('gui/501/test', timeout=.2, runner=run,
                clock=lambda: ticks[0], sleep=lambda n: ticks.__setitem__(0,ticks[0]+n))
        self.assertFalse(any('kill' in a or 'bootstrap' in a for a in calls))

    def test_reused_pid_is_not_our_process(self):
        self.assertFalse(lifecycle.process_remains({'pid':12,'program':'/test/webcode'},
            lambda _:result(0, 'S /unrelated/editor\n')))

    def test_bootstrap_failure_not_automatically_retried(self):
        calls=[]
        def run(args): calls.append(args); return result(5,error='Input/output error')
        with self.assertRaisesRegex(RuntimeError, 'exit 5'):
            lifecycle.load('gui/501','/tmp/test.plist',run)
        self.assertEqual(len(calls),1)

    def test_unload_failure_is_not_ignored(self):
        calls=[]
        def run(args):
            calls.append(args)
            return result(5,error='denied') if args[1]=='bootout' else result(0,'state = running\npid = 12')
        with self.assertRaisesRegex(RuntimeError,'unload failed'):
            lifecycle.stop_and_wait('gui/501/test',runner=run)
        self.assertEqual(len(calls),2)

    def test_nonexistent_process_is_distinct_from_inspection_error(self):
        self.assertFalse(lifecycle.process_remains({'pid':12,'program':'/test/webcode'},lambda _:result(1)))
        with self.assertRaisesRegex(RuntimeError,'Cannot verify'):
            lifecycle.process_remains({'pid':12,'program':'/test/webcode'},lambda _:result(2,error='denied'))


if __name__ == '__main__':
    unittest.main()
