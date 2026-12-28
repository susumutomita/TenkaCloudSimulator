"""stack_database.py against a metadata address of this test, without PostgreSQL."""
import http.server
import json
import pathlib
import tempfile
import threading
import types
import unittest
from unittest import mock

import stack_database

SETTINGS = {'Address': '10.0.2.6', 'Endpoint': 'db.0.us-east-1.rds.simulator.invalid', 'Port': 5433, 'Reachable': True,
            'Database': 'app', 'Username': 'operator', 'Password': "it's \\ a : password"}


class StackDatabaseTest(unittest.TestCase):
    def setUp(self):
        test, self.answer, self.reports = self, (404, b''), []

        class Metadata(http.server.BaseHTTPRequestHandler):
            def reply(self, status, body):
                self.send_response(status)
                self.send_header('Content-Length', str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def do_PUT(self):
                body = self.rfile.read(int(self.headers.get('Content-Length', 0)))
                if self.path == '/latest/api/token':
                    return self.reply(200, b'token')
                test.reports.append((self.headers['X-aws-ec2-metadata-token'], json.loads(body)))
                return self.reply(204, b'')

            def do_GET(self):
                self.reply(*(test.answer if self.headers['X-aws-ec2-metadata-token'] == 'token' else (401, b'')))

            def log_message(self, *_):
                pass

        server = http.server.ThreadingHTTPServer(('127.0.0.1', 0), Metadata)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.root, self.commands = pathlib.Path(folder.name), []
        (self.root / 'hosts').write_text('127.0.0.1 localhost\n')
        for name, value in {'METADATA': f'http://127.0.0.1:{server.server_port}', 'SETTINGS': self.root / 'etc/database.json', 'DATA': self.root,
                            'HOSTS': self.root / 'hosts'}.items():
            self.patch(stack_database, name, value)
        self.patch(stack_database.shutil, 'chown', lambda *_: None)
        self.patch(stack_database.subprocess, 'run', self.run_command)

    def patch(self, *target):
        patcher = mock.patch.object(*target)
        patcher.start()
        self.addCleanup(patcher.stop)

    def run_command(self, command, **options):
        self.commands.append((command, options.get('input')))
        return types.SimpleNamespace(stdout='15.19\n')

    def test_a_machine_without_a_database(self):
        self.assertEqual(stack_database.prepare(), stack_database.SKIP)
        self.assertEqual((list(self.root.glob('etc')), self.commands), ([], []))

    def test_settings_and_report(self):
        self.answer = (200, json.dumps(SETTINGS).encode())
        self.assertEqual(stack_database.prepare(), stack_database.RUN)
        self.assertEqual(self.commands[0][0], ['ip', 'address', 'replace', '10.0.2.6/32', 'dev', 'lo'])
        self.assertIn("listen_addresses = '10.0.2.6'\nport = 5433\n", (self.root / 'tenkacloud.conf').read_text())
        self.assertEqual(stack_database.SETTINGS.stat().st_mode & 0o777, 0o600)
        self.assertEqual(stack_database.finish(), 0)
        self.assertIn("ALTER ROLE \"operator\" LOGIN CREATEDB CREATEROLE PASSWORD 'it''s \\ a : password';\n", self.commands[-2][1])
        self.assertEqual(self.reports, [('token', {'Version': '15.19'})])
        self.assertNotIn('Password', json.loads(stack_database.SETTINGS.read_text()))
        # The machine starts again: nobody asks for the settings or reports twice.
        self.answer, count = (404, b''), len(self.commands)
        self.assertEqual((stack_database.prepare(), stack_database.finish(), len(self.reports)), (stack_database.RUN, 0, 1))
        self.assertEqual((self.root / 'hosts').read_text(), '127.0.0.1 localhost\n10.0.2.6 db.0.us-east-1.rds.simulator.invalid\n')
        self.assertGreater(len(self.commands), count)

    def test_closed_security_group(self):
        self.answer = (200, json.dumps({**SETTINGS, 'Reachable': False}).encode())
        self.assertEqual(stack_database.prepare(), stack_database.RUN)
        self.assertNotIn('ip', [command[0] for command, _ in self.commands])
        self.assertIn("listen_addresses = ''\n", (self.root / 'tenkacloud.conf').read_text())


if __name__ == '__main__':
    unittest.main()
