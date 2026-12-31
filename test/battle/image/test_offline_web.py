"""One request through offline_web.py while it records, and again without a relay."""
import concurrent.futures
import http.client
import http.server
import io
import pathlib
import ssl
import subprocess
import tempfile
import threading
import unittest
import unittest.mock

import build_bundle
import offline_web


class Relay(http.server.BaseHTTPRequestHandler):
    """Stands in for repo_relay.py: the URL arrives as the request target."""
    seen, cut = [], False

    def do_GET(self):
        self.seen.append((self.path, self.headers.get('Range')))
        body = self.path.encode() * (1 if 'small' in self.path else 200_000)
        self.send_response_only(206 if self.headers.get('Range') else 200)
        self.send_header('Content-Length', str(len(body) + ('/cut' in self.path or self.cut)))
        self.flush_headers()
        self.wfile.write(b'X-Origin: kept\r\n folded\r\n')
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *_):
        pass


def serve(handler):
    server = http.server.ThreadingHTTPServer(('127.0.0.1', 0), handler)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    return server


class OfflineWebTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.store = pathlib.Path(directory.name)
        subprocess.run(build_bundle.authority_command(self.store), check=True, capture_output=True)
        certificates = offline_web.Certificates(self.store)
        self.addCleanup(offline_web.shutil.rmtree, certificates.work)
        self.handler = type('Proxy', (offline_web.Handler,), {
            'store': self.store, 'certificates': certificates, 'log_message': lambda *_: None})
        proxy = serve(self.handler)
        self.addCleanup(proxy.server_close)
        self.addCleanup(proxy.shutdown)
        self.proxy = proxy.server_address
        Relay.seen = []

    def get(self, host, path, **headers):
        trust = ssl.create_default_context(cafile=str(self.store / 'ca.pem'))
        connection = http.client.HTTPSConnection(*self.proxy, context=trust, timeout=20)
        connection.set_tunnel(host, 443)
        try:
            connection.request('GET', path, headers=headers)
            answer = connection.getresponse()
            return answer.status, answer.getheader('X-Origin'), answer.read()
        finally:
            connection.close()

    def test_the_guest_gets_the_recorded_answers_and_nothing_else(self):
        relay = serve(Relay)
        self.addCleanup(relay.server_close)
        self.handler.relay = '127.0.0.1:%d' % relay.server_address[1]
        first = self.get('tools.example.com', '/small')
        part = self.get('tools.example.com', '/small', Range='bytes=0-3')
        layer = self.get('images.example.com', '/layer', **{'User-Agent': 'docker/25.0'})
        self.assertEqual(first, (200, 'kept folded', b'https://tools.example.com/small'))
        self.assertEqual((part[0], layer[0], len(layer[2])), (206, 200, 200_000 * len('https://images.example.com/layer')))
        self.assertEqual(Relay.seen, [('https://tools.example.com/small', None), ('https://tools.example.com/small', 'bytes=0-3'),
                                      ('https://images.example.com/layer', None)])

        relay.shutdown()
        self.handler.relay = None
        self.assertEqual(self.get('tools.example.com', '/small'), first)
        self.assertEqual(self.get('tools.example.com', '/small', Range='bytes=0-3'), part)
        # Not asked before; asked with another header; a layer, which dockerd keeps itself.
        self.assertEqual(self.get('tools.example.com', '/other')[0], 504)
        self.assertEqual(self.get('tools.example.com', '/small', Range='bytes=4-')[0], 504)
        self.assertEqual(self.get('images.example.com', '/layer')[0], 504)
        self.assertEqual(len(Relay.seen), 3)

    def test_a_download_that_ends_early_is_an_error_and_is_not_kept(self):
        relay = serve(Relay)
        self.addCleanup(relay.server_close)
        self.addCleanup(relay.shutdown)
        self.handler.relay = '127.0.0.1:%d' % relay.server_address[1]
        self.assertEqual(self.get('tools.example.com', '/cut/small')[0], 502)
        with self.assertRaises(http.client.IncompleteRead):
            self.get('images.example.com', '/cut', **{'User-Agent': 'docker/25.0'})
        kept = {'ca.pem', 'ca.key'}
        self.assertEqual({path.name for path in self.store.iterdir()} - kept, set())
        # An earlier complete answer stays when the same request is cut.
        first = self.get('tools.example.com', '/small')
        with unittest.mock.patch.object(Relay, 'cut', True):
            self.assertEqual(self.get('tools.example.com', '/small')[0], 502)
        self.handler.relay = None
        self.assertEqual(self.get('tools.example.com', '/small'), first)

    def test_equal_requests_at_the_same_time_all_get_the_answer(self):
        relay = serve(Relay)
        self.addCleanup(relay.server_close)
        self.addCleanup(relay.shutdown)
        self.handler.relay = '127.0.0.1:%d' % relay.server_address[1]
        with concurrent.futures.ThreadPoolExecutor(8) as clients:
            answers = list(clients.map(lambda _: self.get('tools.example.com', '/small'), range(80)))
        self.assertEqual(set(answers), {(200, 'kept folded', b'https://tools.example.com/small')})

    def test_aws_is_the_simulator_in_the_guest_and_nothing_in_the_recording(self):
        class Simulator(http.server.BaseHTTPRequestHandler):
            def do_PUT(self):
                body = self.rfile.read(int(self.headers['Content-Length']))
                self.send_response(200)
                seen = f'{self.headers["Host"]}{self.path} {body.decode()} {self.headers["Transfer-Encoding"]}'.encode()
                self.send_header('Content-Length', str(len(seen)))
                self.end_headers()
                self.wfile.write(seen)

            def log_message(self, *_):
                pass

        simulator = serve(Simulator)
        self.addCleanup(simulator.server_close)
        self.addCleanup(simulator.shutdown)
        self.handler.aws = '127.0.0.1:%d' % simulator.server_address[1]
        trust = ssl.create_default_context(cafile=str(self.store / 'ca.pem'))
        connection = http.client.HTTPSConnection(*self.proxy, context=trust, timeout=20)
        connection.set_tunnel('backup.s3.us-east-1.amazonaws.com', 443)
        signed = {'Authorization': 'AWS4-HMAC-SHA256 Credential=x'}
        connection.request('PUT', '/a%20b?x-id=PutObject', iter([b'seed ', b'data']), signed, encode_chunked=True)  # as the AWS CLI does
        answer = connection.getresponse()
        self.assertEqual((answer.status, answer.read()), (200, b'backup.s3.us-east-1.amazonaws.com/a%20b?x-id=PutObject seed data None'))
        connection.close()
        self.assertEqual({path.name for path in self.store.iterdir()}, {'ca.pem', 'ca.key'})

        relay = serve(Relay)
        self.addCleanup(relay.server_close)
        self.addCleanup(relay.shutdown)
        self.handler.relay = '127.0.0.1:%d' % relay.server_address[1]
        self.assertEqual(self.get('sts.us-east-1.amazonaws.com', '/', **signed)[0], 403)
        self.assertEqual((self.store / 'aws-called').read_text(), 'sts.us-east-1.amazonaws.com')
        # A download from a name of AWS is one like any other, and shows that the script went on.
        download = self.get('awscli.amazonaws.com', '/small')
        self.assertEqual((download[0], (self.store / 'aws-called').exists()), (200, False))
        self.handler.relay = None
        self.assertEqual(self.get('awscli.amazonaws.com', '/small'), download)

    def test_private_registry_streams_both_ways_and_never_reaches_the_recorder(self):
        host = '000000000000.dkr.ecr.us-east-1.amazonaws.com'
        first, resume = threading.Event(), threading.Event()
        path = '/v2/team/app/blobs/uploads/id'
        block = b'x' * (1 << 20)
        seen = []

        class Registry(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                if self.path == '/v2/':
                    self.send_response(401)
                    self.send_header('WWW-Authenticate', 'Basic realm="registry"')
                    self.send_header('Content-Length', '0')
                    self.end_headers()
                    return
                self.send_response(206)
                self.send_header('Docker-Content-Digest', 'sha256:abc')
                self.send_header('Content-Length', str(2 * len(block)))
                self.end_headers()
                self.wfile.write(block)
                if resume.wait(10):
                    self.wfile.write(block)

            def do_PATCH(self):
                chunked = self.headers.get('Transfer-Encoding') == 'chunked'
                size = int(self.rfile.readline(), 16) if chunked else int(self.headers['Content-Length'])
                total = 0
                while size:
                    data = self.rfile.read(min(size, offline_web.BLOCK))
                    if not data:
                        break
                    first.set()
                    total += len(data)
                    size -= len(data)
                    if chunked and not size:
                        self.rfile.readline()
                        size = int(self.rfile.readline(), 16)
                seen.append((self.headers['Host'], self.headers['Authorization'], self.path, total))
                self.send_response(202)
                self.send_header('Location', path)
                self.send_header('Docker-Upload-UUID', 'id')
                self.send_header('Range', f'0-{total - 1}')
                self.send_header('Content-Length', '0')
                self.end_headers()

            def log_message(self, *_):
                pass

        registry = serve(Registry)
        self.addCleanup(registry.server_close)
        self.addCleanup(registry.shutdown)
        self.handler.aws = '127.0.0.1:%d' % registry.server_address[1]
        trust = ssl.create_default_context(cafile=str(self.store / 'ca.pem'))
        connection = http.client.HTTPSConnection(*self.proxy, context=trust, timeout=20)
        self.addCleanup(connection.close)
        connection.set_tunnel(host, 443)
        connection.request('GET', '/v2/')
        response = connection.getresponse()
        self.assertEqual((response.status, response.getheader('WWW-Authenticate'), response.read()), (401, 'Basic realm="registry"', b''))

        def upload():
            yield block
            self.assertTrue(first.wait(10), 'proxy buffered the upload')
            yield block

        for length in ({}, {'Content-Length': str(len(block) * 2)}):
            first.clear()
            connection.request('PATCH', path, upload(), {'Authorization': 'Basic test', **length})
            response = connection.getresponse()
            self.assertEqual((response.status, response.getheader('Location'), response.getheader('Range'),
                              response.getheader('Docker-Upload-UUID'), response.read()), (202, path, '0-2097151', 'id', b''))
        self.assertEqual(seen, [(host, 'Basic test', path, 2 * len(block))] * 2)
        connection.request('GET', '/v2/team/app/blobs/sha256:abc', headers={'Range': 'bytes=1-'})
        response = connection.getresponse()
        self.assertEqual((response.status, response.getheader('Docker-Content-Digest')), (206, 'sha256:abc'))
        self.assertEqual(response.read(len(block)), block)
        resume.set()
        self.assertEqual(response.read(), block)
        self.assertEqual({p.name for p in self.store.iterdir()}, {'ca.pem', 'ca.key'})

        relay = serve(Relay)
        self.addCleanup(relay.server_close)
        self.addCleanup(relay.shutdown)
        self.handler.relay = '127.0.0.1:%d' % relay.server_address[1]
        connection.request('PATCH', path, b'payload', {'Authorization': 'Basic test'})
        self.assertEqual(connection.getresponse().status, 403)
        self.assertEqual((self.store / 'aws-called').read_text(), host)
        self.assertEqual((len(seen), Relay.seen), (2, []))

    def test_registry_can_refuse_a_layer_while_the_proxy_is_still_sending(self):
        class Registry(http.server.BaseHTTPRequestHandler):
            def do_PATCH(self):
                self.rfile.read(1 << 20)
                self.send_response_only(403)
                self.send_header('Content-Length', '6')
                self.send_header('Connection', 'close')
                self.end_headers()
                self.wfile.write(b'DENIED')

        registry = serve(Registry)
        self.addCleanup(registry.server_close)
        self.addCleanup(registry.shutdown)
        request = self.handler.__new__(self.handler)
        request.aws = '127.0.0.1:%d' % registry.server_address[1]
        request.origin = 'https://000000000000.dkr.ecr.us-east-1.amazonaws.com'
        request.command, request.path = 'PATCH', '/v2/team/app/blobs/uploads/id'
        request.request_version = 'HTTP/1.1'
        request.close_connection = False
        request.headers = http.client.HTTPMessage()
        request.headers['Content-Length'] = str(8 << 20)
        request.rfile, request.wfile = io.BytesIO(b'x' * (8 << 20)), io.BytesIO()
        request.call_aws(True)
        self.assertTrue(request.wfile.getvalue().startswith(b'HTTP/1.1 403 '))
        self.assertTrue(request.wfile.getvalue().endswith(b'\r\n\r\nDENIED'))
        if request.rfile.tell() < 8 << 20:
            self.assertTrue(request.close_connection)

    def test_only_https_names_get_a_tunnel(self):
        for target in ('tools.example.com:80', '127.0.0.1:443', 'localhost:443', 'a.example.com/x:443',
                       'a-.example.com:443', 'a..example.com:443', 'A.example.com:443'):
            connection = http.client.HTTPConnection(*self.proxy, timeout=20)
            connection.request('CONNECT', target)
            self.assertEqual(connection.getresponse().status, 403, target)
            connection.close()


class ExerciseBootTests(unittest.TestCase):
    def test_only_the_throwaway_boot_can_write_to_the_cargo_disk_and_none_to_the_image(self):
        def drives(**options):
            command = build_bundle.builder_command('qemu', 'image', 'seed', 'log', 2, **options)
            return [command[i + 1] for i, word in enumerate(command) if word == '-drive']

        plain = drives()
        self.assertEqual(plain, ['file=image,if=virtio,format=qcow2,snapshot=off', 'file=seed,if=virtio,format=raw,readonly=on'])
        self.assertEqual(drives(cargo='cargo'), [*plain, 'file=cargo,if=virtio,format=raw,readonly=on'])
        self.assertEqual(drives(cargo='cargo', throwaway=True),
                         ['file=image,if=virtio,format=qcow2,snapshot=on', plain[1], 'file=cargo,if=virtio,format=raw,readonly=off'])


if __name__ == '__main__':
    unittest.main()
