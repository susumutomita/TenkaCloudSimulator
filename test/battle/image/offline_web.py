#!/usr/bin/env python3
"""The web of one start script, kept inside the guest image.

A guest has no route to the Internet, but the start script of an exercise often
clones a repository and downloads tools. This proxy on the guest's own loopback
answers such requests with what the image builder recorded:

  offline_web.py STORE         answers from STORE; anything else is a 504
  offline_web.py STORE RELAY   fetches through repo_relay.py and fills STORE

A signed request to AWS is neither recorded nor kept: in the guest the simulator
answers it at the metadata address. In the recording it is refused.

curl, git and dockerd reach it through HTTPS_PROXY. It ends their TLS with
certificates of a CA that the builder creates for this one image, so only
programs that use the guest's own trust store accept it: not containers.
STORE/ca.pem and STORE/ca.key are that CA. The same request gets the same
answer: method, URL, Range and body select it. Answers to dockerd of more than
4 MiB are not kept, because the layers are in dockerd's own storage.
"""
import hashlib
import http.client
import http.server
import io
import json
import os
import pathlib
import re
import shutil
import ssl
import subprocess
import sys
import tempfile
import threading
import urllib.parse

PORT = 3128
LAYER = 4 << 20
HOP = {'connection', 'keep-alive', 'proxy-authenticate', 'proxy-authorization', 'proxy-connection',
       'te', 'trailer', 'transfer-encoding', 'upgrade', 'set-cookie'}
AWS = '.amazonaws.com'
METADATA = '169.254.169.254:80'
LABEL = re.compile(r'[a-z0-9-]{1,63}')


def is_host_name(name):
    """A DNS name with a dot in it, in lower case: no address, no localhost."""
    labels = name.split('.')
    return (len(name) <= 253 and len(labels) > 1 and len(labels[-1]) > 1 and labels[-1].isalpha()
            and all(LABEL.fullmatch(label) and '-' not in (label[0], label[-1]) for label in labels))


def one_line(text):
    """A header can be folded over several lines, and an answer from here never is."""
    return text.replace('\r', '').replace('\n', '')


class Certificates:
    """One key, and one certificate for each host that a client asks for."""

    def __init__(self, store):
        self.ca, self.lock, self.contexts = store, threading.Lock(), {}
        self.work = pathlib.Path(tempfile.mkdtemp(prefix='offline-web-'))
        self.openssl('ecparam', '-name', 'prime256v1', '-genkey', '-noout', '-out', 'host.key')

    def openssl(self, *arguments):
        subprocess.run(['openssl', *arguments], cwd=self.work, check=True, capture_output=True)

    def context(self, host):
        with self.lock:
            if host not in self.contexts:
                (self.work / 'extensions').write_text(
                    f'subjectAltName=DNS:{host}\nextendedKeyUsage=serverAuth\nauthorityKeyIdentifier=keyid\n')
                self.openssl('req', '-new', '-key', 'host.key', '-subj', '/CN=offline-web', '-out', 'host.csr')
                self.openssl('x509', '-req', '-in', 'host.csr', '-CA', str(self.ca / 'ca.pem'), '-CAkey', str(self.ca / 'ca.key'),
                             '-set_serial', str(len(self.contexts) + 2), '-days', '3650', '-extfile', 'extensions', '-out', 'host.pem')
                context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
                context.load_cert_chain(self.work / 'host.pem', self.work / 'host.key')
                self.contexts[host] = context
            return self.contexts[host]


class Handler(http.server.BaseHTTPRequestHandler):
    protocol_version = 'HTTP/1.1'
    origin = ''  # https://host of the tunnel that this connection opened
    store = relay = certificates = None
    aws = METADATA

    def do_CONNECT(self):
        host, _, port = self.path.rpartition(':')
        if self.origin or port != '443' or not is_host_name(host):
            self.send_error(403, 'only https on port 443 is kept')
            return
        context = self.certificates.context(host)
        self.send_response(200, 'Connection established')
        self.end_headers()
        self.connection = context.wrap_socket(self.connection, server_side=True)
        self.rfile, self.wfile = self.connection.makefile('rb', self.rbufsize), self.connection.makefile('wb', self.wbufsize)
        self.origin, self.close_connection = f'https://{host}', False

    def finish(self):
        super().finish()
        if self.origin:
            self.connection.close()

    def content(self):
        if 'chunked' not in self.headers.get('Transfer-Encoding', '').lower():
            return self.rfile.read(int(self.headers.get('Content-Length') or 0))
        chunks = []
        while size := int(self.rfile.readline(1024).split(b';')[0], 16):
            chunks.append(self.rfile.read(size))
            self.rfile.readline(1024)
        while self.rfile.readline(65536).strip():
            pass
        return b''.join(chunks)

    def call_aws(self, body):
        """The simulator answers under the name that the client signed as its host."""
        headers = {k: v for k, v in self.headers.items() if k.lower() not in HOP | {'expect'}}
        connection = http.client.HTTPConnection(self.aws, timeout=90)
        try:
            connection.request(self.command, self.path, body or None, headers)
            response = connection.getresponse()
            data = response.read()
        except (OSError, http.client.HTTPException) as error:
            self.log_message('AWS request failed: %r', error)
            self.send_error(502, 'the simulator did not answer')
            return
        finally:
            connection.close()
        kept = [[k, v] for k, v in response.getheaders() if k.lower() not in HOP]
        self.reply(response.status, kept, io.BytesIO(data), len(data))

    def answer(self):
        url = self.origin + self.path
        if not self.origin and urllib.parse.urlsplit(url).scheme != 'http':
            self.send_error(400)
            return
        body = self.content()
        # Public downloads have names of AWS too; only a call of its API is signed.
        called = self.store / 'aws-called'
        if self.origin.endswith(AWS) and self.headers.get('Authorization', '').startswith('AWS4-HMAC-SHA256 '):
            if self.relay is None:
                self.call_aws(body)
                return
            called.write_text(self.origin.removeprefix('https://'))
            self.send_error(403, 'the recording has no AWS')
            return
        if self.relay is not None:
            called.unlink(missing_ok=True)  # The script went on after that call.
        key = hashlib.sha256(json.dumps([self.command, url, self.headers.get('Range'), hashlib.sha256(body).hexdigest()]).encode()).hexdigest()
        if self.relay is not None and not self.record(url, body, key):
            return
        try:
            kept = json.loads((self.store / f'{key}.json').read_text())
        except FileNotFoundError:
            self.log_message('not recorded: %s %s', self.command, url)
            self.send_error(504, 'not recorded in this image')
            return
        with open(self.store / f'{key}.body', 'rb') as source:
            self.reply(kept['status'], kept['headers'], source, os.fstat(source.fileno()).st_size)

    do_GET = do_HEAD = do_POST = do_PUT = do_DELETE = answer

    def reply(self, status, headers, source, size):
        self.send_response_only(status)
        for name, value in headers:
            if name.lower() != 'content-length' or self.command == 'HEAD':
                self.send_header(one_line(name), one_line(value))
        if self.command != 'HEAD' and status not in (204, 304):
            self.send_header('Content-Length', str(size))
        self.end_headers()
        if self.command != 'HEAD':
            shutil.copyfileobj(source, self.wfile, 1 << 20)

    def record(self, url, body, key):
        """Keeps the answer and returns true, or answers by itself: with a layer, or
        with a 502 if the relay ended before the length that it promised."""
        connection = http.client.HTTPConnection(self.relay, timeout=600)
        headers = {k: v for k, v in self.headers.items() if k.lower() not in HOP}
        connection.request(self.command, url, body or None, headers)
        response = connection.getresponse()
        kept = [[k, v] for k, v in response.getheaders() if k.lower() not in HOP]
        docker = re.match(r'(docker|buildkit|containerd)/', self.headers.get('User-Agent', '')) is not None
        layer = docker and self.command == 'GET' and (response.length or 0) > LAYER
        if layer:
            self.reply(response.status, kept, response, response.length)
            self.close_connection = self.close_connection or response.length != 0
            connection.close()
            return False
        # The same request can be answered at the same time, so only whole files get their names.
        with tempfile.TemporaryDirectory(dir=self.store, prefix='part-') as part:
            with open(pathlib.Path(part, 'body'), 'wb') as out:
                shutil.copyfileobj(response, out, 1 << 20)
            complete = response.length == 0  # what is left; None if the relay named no length
            connection.close()
            if complete:
                pathlib.Path(part, 'json').write_text(json.dumps({'method': self.command, 'url': url, 'status': response.status, 'headers': kept}))
                for name in ('body', 'json'):
                    pathlib.Path(part, name).replace(self.store / f'{key}.{name}')
        if not complete:
            self.send_error(502, 'the relay ended early')
        return complete


def main():
    Handler.store = pathlib.Path(sys.argv[1]).resolve()
    Handler.relay = sys.argv[2] if len(sys.argv) > 2 else None
    Handler.certificates = Certificates(Handler.store)
    http.server.ThreadingHTTPServer(('127.0.0.1', PORT), Handler).serve_forever()


if __name__ == '__main__':
    main()
