"""Regression tests for managed OAuth identity; no real services are touched."""
import importlib.util
from pathlib import Path
import subprocess
import unittest
from unittest.mock import patch


def load(name, filename):
    spec = importlib.util.spec_from_file_location(name, Path(__file__).with_name(filename))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


deploy = load('webcode_deploy_auth', 'deploy-auth-macos.py')
reconcile = load('webcode_reconcile_auth', 'reconcile-auth-macos.py')


def result(stdout='', code=0, stderr=''):
    return subprocess.CompletedProcess([], code, stdout, stderr)


class AuthSupervisionTests(unittest.TestCase):
    def test_verified_listener_matches_managed_pid_and_binary(self):
        with patch.object(deploy.subprocess, 'run', side_effect=[result('program = /release/webcode-auth\npid = 42\n'), result('42\n')]):
            self.assertEqual(deploy.supervised_pid('gui/501/test', 7363, '/release/webcode-auth'), 42)

    def test_healthy_old_listener_cannot_verify_new_binary(self):
        with patch.object(deploy.subprocess, 'run', side_effect=[result('program = /new/webcode-auth\npid = 43\n'), result('42\n')]):
            self.assertIsNone(deploy.supervised_pid('gui/501/test', 7363, '/new/webcode-auth'))

    def test_wrong_managed_executable_rejected(self):
        with patch.object(deploy.subprocess, 'run', return_value=result('program = /old/webcode-auth\npid = 42\n')):
            self.assertIsNone(deploy.supervised_pid('gui/501/test', 7363, '/new/webcode-auth'))

    def test_unloaded_agent_rejected(self):
        with patch.object(deploy.subprocess, 'run', return_value=result(code=113)):
            self.assertIsNone(deploy.supervised_pid('gui/501/test', 7363, '/release/webcode-auth'))

    def test_orphan_preflight_refuses_before_mutation(self):
        with patch.object(deploy, 'listener_pids', return_value={42}), patch.object(deploy, 'supervised_pid', return_value=None):
            with self.assertRaisesRegex(RuntimeError, 'reconcile-auth-macos.py'):
                deploy.preflight_supervision('gui/501/test', 7363, '/release/webcode-auth')

    def test_inspection_error_is_not_treated_as_no_listener(self):
        with patch.object(deploy.subprocess, 'run', return_value=result(code=1, stderr='inspection unavailable')):
            with self.assertRaisesRegex(RuntimeError, 'Unable to inspect'):
                deploy.listener_pids(7363)

    def test_pid_change_does_not_kill_an_unrelated_process(self):
        with patch.object(reconcile, 'listener', return_value={'pid':43, 'program':'/other'}), patch.object(reconcile.os, 'kill') as kill:
            with self.assertRaisesRegex(RuntimeError, 'Listener changed'):
                reconcile.stop_exact(7363, {'pid':42, 'program':'/release/webcode-auth'})
            kill.assert_not_called()

    def test_ready_requires_a_replacement_pid_and_matching_supervision(self):
        old = {'pid':42,'program':'/release/webcode-auth'}
        new = {'pid':43,'program':'/release/webcode-auth'}
        with patch.object(reconcile, 'managed', side_effect=[old,new]), patch.object(reconcile, 'listener', side_effect=[old,new]), patch.object(reconcile, 'discovery', return_value={'pkce':['S256']}) as discovery, patch.object(reconcile.time, 'sleep'):
            verified = reconcile.wait_ready('gui/501/test',7363,Path('/release/webcode-auth'),{},42)
            self.assertEqual(verified['pid'],43)
            discovery.assert_called_once()


if __name__ == '__main__':
    unittest.main()
