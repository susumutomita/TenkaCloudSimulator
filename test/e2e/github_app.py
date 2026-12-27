"""Exercise a synthetic GitHub App against a new, loopback-only Forgejo."""
import argparse
import base64
from contextlib import contextmanager
import hashlib
import http.client
import json
from pathlib import Path
import secrets
import socket
import ssl
import subprocess
import tempfile
import time
from urllib.parse import urlsplit

from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import padding, rsa

from aws_catalog import BINARY

SAMPLE = b'local library\n' + bytes(range(256))


def request(origin, path, method='GET', data=None, authorization=None, ca=None, status=200):
    address = urlsplit(origin)
    assert address.hostname == '127.0.0.1' and address.port
    if ca:
        assert address.scheme == 'https'
        conn = http.client.HTTPSConnection(address.hostname, address.port, timeout=10,
                                           context=ssl.create_default_context(cafile=ca))
    else:
        assert address.scheme == 'http'
        conn = http.client.HTTPConnection(address.hostname, address.port, timeout=10)
    headers = {}
    if authorization:
        headers['Authorization'] = authorization
    if data is not None:
        headers['Content-Type'] = 'application/json'
        data = json.dumps(data).encode()
    try:
        conn.request(method, path, data, headers)
        response = conn.getresponse()
        body = response.read()
        assert response.status == status, (method, path, response.status, status)
        return json.loads(body) if body and status < 300 else None
    finally:
        conn.close()


@contextmanager
def forgejo(binary):
    with tempfile.TemporaryDirectory() as tmp, socket.socket() as listener:
        home = Path(tmp)
        listener.bind(('127.0.0.1', 0))
        origin = f'http://127.0.0.1:{listener.getsockname()[1]}'
        config = home / 'app.ini'
        config.write_text(f"""[server]
HTTP_ADDR = 127.0.0.1
HTTP_PORT = {listener.getsockname()[1]}
ROOT_URL = {origin}/
DISABLE_SSH = true
APP_DATA_PATH = {home}/data
[database]
DB_TYPE = sqlite3
PATH = {home}/forgejo.db
[repository]
ROOT = {home}/repos
[security]
INSTALL_LOCK = true
[service]
DISABLE_REGISTRATION = true
[actions]
ENABLED = false
[federation]
ENABLED = false
[picture]
DISABLE_GRAVATAR = true
DISABLE_FEDERATED_AVATAR = true
[cron]
ENABLED = false
[log]
LEVEL = Error
""")
        env = {'HOME': tmp, 'PATH': '/usr/local/bin:/usr/bin:/bin', 'GIT_CONFIG_NOSYSTEM': '1'}
        command = [str(binary), '--work-path', tmp, '--config', str(config)]
        subprocess.run(command + ['migrate'], cwd=tmp, env=env, stdout=subprocess.DEVNULL, check=True)
        subprocess.run(command + ['admin', 'user', 'create', '--username', 'reader',
                                  '--email', 'reader@example.invalid', '--random-password', '--must-change-password=false'],
                       cwd=tmp, env=env, capture_output=True, check=True)
        created = subprocess.run(command + ['admin', 'user', 'generate-access-token', '--username', 'reader',
                                             '--raw', '--scopes', 'write:repository,write:user'],
                                 cwd=tmp, env=env, capture_output=True, check=True, text=True)
        listener.close()
        server = subprocess.Popen(command + ['web'], cwd=tmp, env=env, stdout=subprocess.DEVNULL)
        try:
            for _ in range(150):
                assert server.poll() is None, 'Forgejo exited before readiness'
                try:
                    request(origin, '/api/v1/version')
                    break
                except OSError:
                    time.sleep(0.1)
            else:
                raise TimeoutError('Forgejo')
            for name in ('books', 'papers', 'hidden'):
                auth = 'token ' + created.stdout.strip()
                request(origin, '/api/v1/user/repos', 'POST',
                        {'name': name, 'private': False, 'auto_init': True, 'default_branch': 'main'}, auth, status=201)
                request(origin, f'/api/v1/repos/reader/{name}/contents/sample.txt', 'POST',
                        {'content': base64.b64encode(SAMPLE).decode(), 'message': 'Add sample'}, auth, status=201)
            def replace_repo():
                request(origin, '/api/v1/repos/reader/books', 'DELETE', authorization=auth, status=204)
                request(origin, '/api/v1/user/repos', 'POST',
                        {'name': 'books', 'private': False, 'auto_init': True, 'default_branch': 'main'}, auth, status=201)
            yield origin, replace_repo
        finally:
            server.terminate()
            server.wait(timeout=30)


def encode(value):
    return base64.urlsafe_b64encode(value).rstrip(b'=')


def sign(key):
    now = int(time.time())
    payload = json.dumps({'iss': 'Iv1.fixture', 'iat': now - 60, 'exp': now + 480}).encode()
    data = encode(b'{"alg":"RS256","typ":"JWT"}') + b'.' + encode(payload)
    return 'Bearer ' + (data + b'.' + encode(key.sign(data, padding.PKCS1v15(), hashes.SHA256()))).decode()


@contextmanager
def app(forge, public, user, seconds):
    with tempfile.TemporaryDirectory() as tmp:
        config = Path(tmp) / 'app.json'
        directory = Path(tmp) / 'app'
        config.write_text(json.dumps({
            'forgejo': forge, 'app_id': 12, 'client_id': 'Iv1.fixture', 'slug': 'library', 'public_key': public,
            'installation_token_seconds': seconds,
            'installations': [{'id': 91, 'account': 'reader', 'repositories': ['books', 'papers']}],
            'user': {'login': 'reader', 'token_sha256': hashlib.sha256(user.encode()).hexdigest()}}))
        with subprocess.Popen([str(BINARY), 'github-app', 'serve', '--config', str(config), '--directory', str(directory)],
                              cwd=tmp, stdout=subprocess.PIPE, text=True, env={'HOME': tmp, 'PATH': '/nonexistent'}) as proc:
            try:
                record = json.loads(proc.stdout.readline())
                yield record['endpoint'], record['ca']
            finally:
                proc.terminate()
                proc.wait(timeout=10)
        assert proc.returncode == 0 and not directory.exists()


def run(binary, emulator_dir, engine, image):
    from github_app_guests import check_guests
    key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    public = key.public_key().public_bytes(serialization.Encoding.PEM, serialization.PublicFormat.SubjectPublicKeyInfo).decode()
    user = 'ghu_local_' + secrets.token_urlsafe(32)
    with forgejo(binary) as (forge, replace_repo):
        mint = '/app/installations/91/access_tokens'
        repos = '/installation/repositories'
        book = '/repos/reader/books'
        refs = '/reader/books.git/info/refs?service=git-upload-pack'

        def api(auth, path, method='GET', data=None, status=200):
            return request(endpoint, path, method, data, auth, ca, status)

        def basic(value):
            return 'Basic ' + base64.b64encode(('x-access-token:' + value).encode()).decode()

        with app(forge, public, user, 600) as (endpoint, ca):
            jwt = sign(key)
            who = 'Bearer ' + user
            assert api(jwt, '/app')['slug'] == 'library'
            assert api(jwt, '/app/installations')[0]['id'] == 91
            assert api(jwt, '/app/installations/91')['account']['login'] == 'reader'
            assert api(jwt, book + '/installation')['id'] == 91
            assert api(who, '/user')['login'] == 'reader'
            assert api(who, '/user/installations')['installations'][0]['id'] == 91
            visible = api(who, '/user/installations/91/repositories')
            assert [item['name'] for item in visible['repositories']] == ['books', 'papers']
            api(who, mint, 'POST', status=401)
            api(jwt, mint, 'POST', {'repositories': ['hidden']}, 422)
            grant = api(jwt, mint, 'POST', {'repositories': ['books']}, 201)
            token = grant['token']
            bearer = 'Bearer ' + token
            listing = api(bearer, repos)
            assert listing['total_count'] == 1 and listing['repositories'] == grant['repositories']
            assert api(bearer, book)['clone_url'] == 'https://github.com/reader/books.git'
            api(bearer, '/repos/reader/hidden', status=404)
            api(bearer, '/repos/reader/papers', status=404)
            api(bearer, '/user/installations', status=401)
            branch, = api(bearer, book + '/branches')
            source, = request(forge, '/api/v1/repos/reader/books/branches')
            assert branch['name'] == 'main' and branch['commit']['sha'] == source['commit']['id']
            narrow = api(jwt, mint, 'POST', {'repository_ids': [grant['repositories'][0]['id']],
                                             'permissions': {'metadata': 'read'}}, 201)
            metadata = 'Bearer ' + narrow['token']
            assert api(metadata, book)['id'] == grant['repositories'][0]['id']
            api(metadata, book + '/branches', status=403)
            api(basic(narrow['token']), refs, status=403)
            print('App selection, repository scope, branches and metadata-only access passed.')
            check_guests(emulator_dir, engine, image, endpoint, ca, token, 'reader', 'books', 'hidden', SAMPLE)
            print('Lambda repository listing, container Git clone and sibling refusal passed.')
            api(bearer, '/installation/token', 'DELETE', status=204)
            api(bearer, repos, status=401)
            api(basic(token), refs, status=401)
            assert api(metadata, book)['name'] == 'books'
        with app(forge, public, user, 2) as (endpoint, ca):
            api(metadata, book, status=401)
            fresh = api(sign(key), mint, 'POST', status=201)['token']
            assert api('Bearer ' + fresh, repos)['total_count'] == 2
            time.sleep(2.1)
            api('Bearer ' + fresh, repos, status=401)
            api(basic(fresh), refs, status=401)
        with app(forge, public, user, 60) as (endpoint, ca):
            fresh = api(sign(key), mint, 'POST', status=201)['token']
            replace_repo()
            api('Bearer ' + fresh, book, status=502)
            api(basic(fresh), refs, status=502)
            api(sign(key), mint, 'POST', status=502)
        print('Revocation, restart, expiry, replacement and cleanup passed.')


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('forgejo_binary', type=Path)
    parser.add_argument('emulator_dir', type=Path)
    parser.add_argument('engine', type=Path)
    parser.add_argument('image', help='Local container image with Node.js, git and sh')
    args = parser.parse_args()
    run(args.forgejo_binary.resolve(strict=True), args.emulator_dir.resolve(strict=True),
        args.engine.resolve(strict=True), args.image)
