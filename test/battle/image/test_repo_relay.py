"""Offline regression checks for the build relay's TLS trust configuration."""
import http.client
import http.server
import os
from pathlib import Path
import runpy
import ssl
import sys
import tempfile
import threading
import unittest
from unittest.mock import patch

import build_bundle

RELAY = Path(__file__).with_name('repo_relay.py')


class RelayTrustTests(unittest.TestCase):
    def load_relay(self, directory, certificate=None, *options):
        return self.load(directory, certificate, *options)['context']

    def load(self, directory, certificate=None, *options):
        environment = dict(os.environ)
        environment.pop('SSL_CERT_FILE', None)
        if certificate is not None:
            environment['SSL_CERT_FILE'] = str(certificate)
        with patch.dict(os.environ, environment, clear=True), \
                patch.object(sys, 'argv', [str(RELAY), directory,
                                          str(Path(directory) / 'provenance.jsonl'), '8099', *options]), \
                patch('http.server.ThreadingHTTPServer') as server:
            namespace = runpy.run_path(str(RELAY))
        server.assert_called_once_with(('127.0.0.1', 8099), namespace['Handler'])
        server.return_value.serve_forever.assert_called_once_with()
        return namespace

    def assert_verified(self, context):
        self.assertEqual(context.verify_mode, ssl.CERT_REQUIRED)
        self.assertTrue(context.check_hostname)

    def test_system_trust_without_environment_specific_ca(self):
        with tempfile.TemporaryDirectory() as directory:
            self.assert_verified(self.load_relay(directory))

    def test_explicit_ca_preserves_verification(self):
        # Reuse an installed public trust anchor, without contacting a server.
        roots = ssl.create_default_context().get_ca_certs(binary_form=True)
        self.assertTrue(roots, 'the test host must have a system trust store')
        with tempfile.TemporaryDirectory() as directory:
            certificate = Path(directory) / 'ca.pem'
            certificate.write_text(ssl.DER_cert_to_PEM_cert(roots[0]))
            context = self.load_relay(directory, certificate)
            self.assert_verified(context)
            self.assertEqual(context.cert_store_stats()['x509_ca'], 1)

    def test_missing_explicit_ca_fails_instead_of_falling_back(self):
        with tempfile.TemporaryDirectory() as directory:
            with self.assertRaises(FileNotFoundError):
                self.load_relay(directory, Path(directory) / 'missing.pem')

    def test_only_named_hosts_are_asked_and_a_cut_answer_is_an_error(self):
        class Upstream(http.server.BaseHTTPRequestHandler):
            protocol_version = 'HTTP/1.1'

            def do_GET(self):
                self.send_response(200)
                self.send_header('Transfer-Encoding', 'chunked')
                self.end_headers()
                self.wfile.write(b'5\r\nwhole\r\n' + (b'0\r\n\r\n' if self.path == '/whole' else b'9\r\ncut'))
                self.close_connection = True

            def log_message(self, *_):
                pass

        with tempfile.TemporaryDirectory() as directory, patch.dict(os.environ, {'no_proxy': '127.0.0.1'}):
            upstream = http.server.ThreadingHTTPServer(('127.0.0.1', 0), Upstream)
            named = '127.0.0.1:%d' % upstream.server_address[1]
            servers = [upstream, http.server.ThreadingHTTPServer(('127.0.0.1', 0), self.load(directory, None, named)['Handler'])]
            for server in servers:
                threading.Thread(target=server.serve_forever, daemon=True).start()
                self.addCleanup(server.server_close)
                self.addCleanup(server.shutdown)
            answers = []
            for url in (f'http://{named}/whole', f'http://{named}/cut', f'http://localhost:{upstream.server_address[1]}/whole',
                        f'http://{named}@localhost/whole', f'ftp://{named}/whole'):
                connection = http.client.HTTPConnection(*servers[1].server_address, timeout=20)
                connection.request('GET', url)
                answer = connection.getresponse()
                answers.append((answer.status, answer.getheader('Content-Length') if answer.status == 200 else None))
                connection.close()
            self.assertEqual(answers, [(200, '5'), (502, None), (403, None), (403, None), (404, None)])
            self.assertEqual(build_bundle.refused_hosts(Path(directory) / 'provenance.jsonl'),
                             {f'{named}@localhost', 'localhost:%d' % upstream.server_address[1]})

    def test_invalid_explicit_ca_fails_instead_of_disabling_tls(self):
        with tempfile.TemporaryDirectory() as directory:
            certificate = Path(directory) / 'invalid.pem'
            certificate.write_text('not a certificate')
            with self.assertRaises(ssl.SSLError):
                self.load_relay(directory, certificate)


if __name__ == '__main__':
    unittest.main()
