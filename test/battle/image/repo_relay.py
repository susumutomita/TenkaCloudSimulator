#!/usr/bin/env python3
"""Loopback-only build helper for the offline guest image builder VM.

GET /cdn/<path>   -> streams https://cdn.amazonlinux.com/<path> fetched through
                     the host's configured HTTPS proxy with TLS verification on.
GET /local/<name> -> serves one of the regular files that were in the local
                     directory when the relay started.
<method> https://… -> for the boot that records an exercise: passes the request
                     to one of the hosts named after the port, by the same proxy
                     with the same verification, and returns the answer, a
                     redirect included. Any other host gets a 403.

Every upstream fetch is appended to a provenance log with its SHA-256. RPM
signatures are still verified inside the guest (gpgcheck=1) with the key that
ships in the official image; this relay is transport only.
"""
import hashlib
import http.server
import json
import os
import shutil
import ssl
import sys
import tempfile
import time
import urllib.request

UPSTREAM = 'https://cdn.amazonlinux.com/'
local_dir, log_path, port = sys.argv[1], sys.argv[2], int(sys.argv[3])
# Use platform trust by default. An explicit CA file must load successfully;
# never replace a missing/invalid override with a different trust source.
context = ssl.create_default_context(cafile=os.environ.get('SSL_CERT_FILE') or None)
LOCAL_FILES = {}
for entry in os.scandir(local_dir):
    if entry.is_file(follow_symlinks=False):
        with open(entry.path, 'rb') as source:
            LOCAL_FILES[entry.name] = source.read()
WEB = {origin: origin for host in sys.argv[4:] for origin in (f'https://{host}', f'http://{host}')}


class KeepRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


exact = urllib.request.build_opener(urllib.request.ProxyHandler(), urllib.request.HTTPSHandler(context=context), KeepRedirect())
opener = urllib.request.build_opener(urllib.request.ProxyHandler(), urllib.request.HTTPSHandler(context=context))


class Handler(http.server.BaseHTTPRequestHandler):
    protocol_version = 'HTTP/1.0'

    def log_message(self, *args):
        pass

    def record(self, entry):
        entry['ts'] = time.strftime('%Y-%m-%dT%H:%M:%SZ', time.gmtime())
        with open(log_path, 'a') as log:
            log.write(json.dumps(entry, sort_keys=True) + '\n')

    def pass_on(self):
        if '://' not in self.path:
            self.send_error(404)
            return
        # As with the local files, the request only selects one of the origins named at startup.
        scheme, _, rest = self.path.partition('://')
        host, _, path = rest.partition('/')
        origin = WEB.get(f'{scheme}://{host}')
        if origin is None:
            self.record({'url': self.path, 'refused': host})
            self.send_error(403, 'the builder does not allow this host')
            return
        body = self.rfile.read(int(self.headers.get('Content-Length') or 0))
        request = urllib.request.Request(f'{origin}/{path}', body or None, method=self.command)
        for name, value in self.headers.items():
            if name.lower() not in ('host', 'connection', 'content-length'):
                request.add_unredirected_header(name, value)
        try:
            response = exact.open(request, timeout=600)
        except urllib.error.HTTPError as error:
            response = error  # An answer like any other: a redirect or a refusal.
        except Exception as error:  # transport failure is reported, never masked
            self.record({'url': self.path, 'error': type(error).__name__})
            self.send_error(502)
            return
        digest, size, source, length = hashlib.sha256(), 0, response, response.headers.get('Content-Length')
        with response, tempfile.TemporaryFile() as whole:
            if length is None and self.command != 'HEAD':
                # This answer goes out without chunks, so only its length tells the
                # client that it is complete. Read it to its end first.
                try:
                    shutil.copyfileobj(response, whole, 1 << 20)
                except Exception as error:
                    self.record({'url': self.path, 'error': type(error).__name__})
                    self.send_error(502)
                    return
                source, length = whole, whole.tell()
                whole.seek(0)
            self.send_response_only(response.status)
            for name, value in response.headers.items():
                if name.lower() not in ('connection', 'transfer-encoding', 'content-length'):
                    self.send_header(name, value)
            if length is not None:
                self.send_header('Content-Length', str(length))
            self.end_headers()
            while chunk := source.read(1 << 20):
                self.wfile.write(chunk)
                digest.update(chunk)
                size += len(chunk)
        entry = {'method': self.command, 'url': self.path, 'status': response.status, 'sha256': digest.hexdigest(), 'bytes': size}
        if self.command != 'HEAD' and response.status not in (204, 304) and size != int(length):
            entry['error'] = 'short'
        self.record(entry)

    do_HEAD = do_POST = do_PUT = do_DELETE = pass_on

    def do_GET(self):
        if self.path.startswith(('https://', 'http://')):
            self.pass_on()
            return
        path = self.path.split('?', 1)[0]
        if '..' in path or '\\' in path:
            self.send_error(400)
            return
        if path.startswith('/local/'):
            # The request only selects one of the files listed at startup; it never forms a path.
            name = path[len('/local/'):]
            data = LOCAL_FILES.get(name)
            if data is None:
                self.send_error(404)
                return
            self.send_response(200)
            self.send_header('Content-Length', str(len(data)))
            self.end_headers()
            self.wfile.write(data)
            self.record({'local': name, 'sha256': hashlib.sha256(data).hexdigest(), 'bytes': len(data)})
            return
        if not path.startswith('/cdn/al2023/'):
            self.send_error(404)
            return
        url = UPSTREAM + path[len('/cdn/'):]
        try:
            with opener.open(url, timeout=120) as response:
                data = response.read()
        except urllib.error.HTTPError as error:
            self.record({'url': url, 'status': error.code})
            self.send_error(error.code)
            return
        except Exception as error:  # transport failure is reported, never masked
            self.record({'url': url, 'error': type(error).__name__})
            self.send_error(502)
            return
        self.send_response(200)
        self.send_header('Content-Length', str(len(data)))
        self.end_headers()
        self.wfile.write(data)
        self.record({'url': url, 'status': 200, 'sha256': hashlib.sha256(data).hexdigest(), 'bytes': len(data)})


http.server.ThreadingHTTPServer(('127.0.0.1', port), Handler).serve_forever()
