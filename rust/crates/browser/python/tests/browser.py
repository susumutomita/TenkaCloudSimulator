"""Run the real worker with synthetic inputs, serving only local files."""
import base64
import json
import os
from pathlib import Path
import shutil
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from threading import Thread
from playwright.sync_api import sync_playwright

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[4]
TARGET = ROOT / 'rust/target'


def encoded(path):
    return base64.b64encode(path.read_bytes()).decode('ascii')


def run():
    fixture = {
        'program': {'guest.py': encoded(HERE / 'guest.py')},
        'modules': {name: encoded(ROOT / 'internal/aws/bridge' / name)
                    for name in ('boto3.py', 'botocore/__init__.py', 'botocore/exceptions.py')},
    }
    files = {
        '/': ('text/html', b'<!doctype html><title>Worker check</title>'),
        '/tests/fixture.json': ('application/json', json.dumps(fixture).encode()),
        '/host.wasm': ('application/wasm', (TARGET / 'wasm32-unknown-unknown/release/tenka_sim_python.wasm').read_bytes()),
    }
    for name in ['tests/check.mjs', 'runner.mjs', 'loader.mjs', 'wasi.mjs']:
        files['/' + name] = ('text/javascript', (HERE.parent / name).read_bytes())
    for name in ['python.wasm.gz', 'stdlib.zip']:
        files['/' + name] = ('application/octet-stream', (TARGET / 'browser-python' / name).read_bytes())
    seen = []

    class Handler(BaseHTTPRequestHandler):
        def do_GET(self):
            if self.path not in files:
                self.send_error(404)
                return
            seen.append(self.path)
            mime, data = files[self.path]
            self.send_response(200)
            self.send_header('Content-Type', mime)
            self.send_header('Content-Length', str(len(data)))
            self.send_header('Content-Security-Policy', "default-src 'self'; script-src 'self' 'wasm-unsafe-eval'")
            self.end_headers()
            self.wfile.write(data)

    with ThreadingHTTPServer(('127.0.0.1', 0), Handler) as server, sync_playwright() as pw:
        Thread(target=server.serve_forever, daemon=True).start()
        origin = f'http://127.0.0.1:{server.server_port}/'
        browser = pw.chromium.launch(executable_path=os.getenv('CHROMIUM_EXECUTABLE') or shutil.which('chromium'))
        try:
            context = browser.new_context(service_workers='block')
            outside = []

            def route(request):
                if request.request.url.startswith(origin):
                    request.continue_()
                else:
                    outside.append(request.request.url)
                    request.abort()

            context.route('**/*', route)
            page = context.new_page()
            page.goto(origin)
            assert not page.evaluate('crossOriginIsolated')
            result = page.evaluate("""() => new Promise(resolve => {
              setTimeout(() => resolve({error: "worker timeout"}), 30000);
              const worker = new Worker('/tests/check.mjs', {type: 'module'});
              worker.onmessage = event => resolve(event.data);
              worker.onerror = event => resolve({error: event.message});
            })""")
            assert 'value' in result, result
            assert not outside
            for path in ('/host.wasm', '/python.wasm.gz', '/stdlib.zip'):
                assert seen.count(path) == 1
            print(json.dumps(dict(result['value'], browser=browser.version, external=0)))
        finally:
            browser.close()
            server.shutdown()


if __name__ == '__main__':
    run()
