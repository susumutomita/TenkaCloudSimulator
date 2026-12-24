"""Real official Python storage SDKs against two authenticated local CLIs.
Google Cloud Storage is served to both google-cloud-storage and
google-api-python-client, each with its default settings.
No SDK install, skip, mocked client, cloud credential discovery, or cloud endpoint.
Azure's two literal dot-segment exclusions are explicitly measured and reported;
the full exact-key oracle remains required for Google Cloud Storage.
"""
import argparse
import base64
import contextlib
import hashlib
import importlib.metadata
import io
import json
import os
from pathlib import Path
import signal
import socket
import subprocess
import tempfile
import time
import traceback
import urllib.error
import urllib.request
from urllib.parse import unquote, urlsplit

KEYS = ('a/b', 'a%2Fb', 'a//b', 'a/./b', 'a/../b', 'a+b', 'a b',
        '日本語/雪', 'a%252Fb', '/leading', 'tail/', 'a/acl/entity')
PROJECT = 'tenkacloud-local'
ACCOUNT = 'tenkacloudlocal'
# The official synchronous Azure SDK uses Requests, which normalizes these paths
# before HTTP transfer. Do not rewrite that transport or pretend the server saw
# the original keys. This explicit, independently asserted subset is not full
# native exact-key parity; all other KEYS must still survive without alteration.
AZURE_NORMALIZED_KEYS = {'a/./b': 'a/b', 'a/../b': 'b'}
AZURE_KEYS = tuple(key for key in KEYS if key not in AZURE_NORMALIZED_KEYS)


class AcceptanceFailure(RuntimeError):
    """Bounded diagnostics without exception text, tokens, headers, or bodies."""

    def __init__(self, phase, error):
        self.phase = phase
        self.error_type = type(error).__name__
        self.status_failure = error.diagnostic if isinstance(error, UnexpectedHTTPStatus) else None
        self.source = next(
            ({'file': Path(frame.filename).name, 'line': frame.lineno,
              'function': frame.name}
             for frame in reversed(traceback.extract_tb(error.__traceback__))
             if Path(frame.filename).resolve() == Path(__file__).resolve()), None)
        super().__init__('Official SDK acceptance failed')


class UnexpectedHTTPStatus(AssertionError):
    def __init__(self, expected, actual, error):
        # An exception's arbitrary text/attributes may include request secrets.
        # Only retain known numeric HTTP status values and the exception class.
        self.diagnostic = {'expected_http_status': expected,
                           'actual_http_status': actual if isinstance(actual, int) else None,
                           'sdk_error_type': type(error).__name__,
                           'sdk_frames': [
                               {'file': Path(frame.filename).name, 'line': frame.lineno,
                                'function': frame.name}
                               for frame in traceback.extract_tb(error.__traceback__)[-8:]
                           ]}
        super().__init__('Official SDK did not report the expected HTTP status')


@contextlib.contextmanager
def acceptance_phase(name):
    try:
        yield
    except AcceptanceFailure:
        raise
    except Exception as error:
        raise AcceptanceFailure(name, error) from None


class MissingSDK(RuntimeError):
    def __init__(self, packages):
        self.packages = packages
        super().__init__('Required official SDK packages are absent')


def bounded_items(items, limit=100):
    result = []
    for item in items:
        if len(result) >= limit:
            raise AssertionError('SDK list exceeded finite acceptance bound')
        result.append(item)
    return result


def require_sdks(selected):
    names = {'gcp': ('google-api-python-client', 'google-cloud-storage', 'google-auth', 'requests'),
             'azure': ('azure-storage-blob', 'azure-core', 'requests')}
    versions, missing = {}, []
    for name in sorted({n for p in selected for n in names[p]}):
        try:
            versions[name] = importlib.metadata.version(name)
        except importlib.metadata.PackageNotFoundError:
            missing.append(name)
    if missing:
        raise MissingSDK(missing)
    return versions


@contextlib.contextmanager
def local_network_only(ports):
    """No DNS, proxies, redirects to outside endpoints, or metadata access.

    Guard applies to SDK/health/control traffic in this single-threaded harness.
    The actual SDK serializers and HTTP transports remain in use, unchanged.
    """
    connect, lookup = socket.socket.connect, socket.getaddrinfo
    saved = {k: v for k, v in os.environ.items() if 'proxy' in k.lower()}
    for key in saved:
        os.environ.pop(key, None)

    def checked_connect(sock, address):
        if not isinstance(address, tuple) or address[0] != '127.0.0.1' or address[1] not in ports:
            raise RuntimeError('Non-approved network destination refused')
        return connect(sock, address)

    def checked_lookup(host, port, *args, **kwargs):
        if host != '127.0.0.1' or int(port) not in ports:
            raise RuntimeError('DNS/non-approved destination refused')
        return lookup(host, port, *args, **kwargs)

    socket.socket.connect, socket.getaddrinfo = checked_connect, checked_lookup
    try:
        yield
    finally:
        socket.socket.connect, socket.getaddrinfo = connect, lookup
        os.environ.update(saved)


def control(url, token, path, data):
    request = urllib.request.Request(url + path, data=json.dumps(data).encode(),
                                    headers={'X-Simulator-Token': token, 'Content-Type': 'application/json'},
                                    method='POST')
    with urllib.request.urlopen(request, timeout=3) as response:
        return json.load(response)


class Team:
    def __init__(self, binary, directory, port):
        self.binary, self.directory, self.port = binary, Path(directory), port
        self.url = f'http://127.0.0.1:{port}'
        self.process = None
        self.log = None

    def start(self):
        self.log = tempfile.TemporaryFile()  # never print token-bearing CLI output
        env = {k: v for k, v in os.environ.items() if 'proxy' not in k.lower()}
        env['PATH'] = '/nonexistent'
        self.process = subprocess.Popen(
            [str(self.binary), '--listen', f'127.0.0.1:{self.port}', '--state',
             str(self.directory / 'state.sqlite'), '--token-file', str(self.directory / 'token')],
            cwd=self.directory, env=env, stdin=subprocess.DEVNULL, stdout=self.log, stderr=self.log)
        deadline = time.monotonic() + 25
        while time.monotonic() < deadline:
            if self.process.poll() is not None:
                raise RuntimeError('CLI exited before readiness (output withheld)')
            try:
                self.token = (self.directory / 'token').read_text().strip()
                req = urllib.request.Request(self.url + '/_simulator/health',
                                             headers={'X-Simulator-Token': self.token})
                with urllib.request.urlopen(req, timeout=1) as response:
                    if response.status == 200:
                        return
            except (OSError, ValueError):
                time.sleep(.05)
        raise TimeoutError('CLI readiness exceeded fixed 25s')

    def stop(self):
        if self.process is None:
            return
        if self.process.poll() is None:
            self.process.send_signal(signal.SIGTERM)
        try:
            code = self.process.wait(timeout=8)
        except subprocess.TimeoutExpired:
            self.process.kill()
            self.process.wait()
            raise AssertionError('CLI failed graceful shutdown') from None
        finally:
            self.log.close()
            self.process = None
        assert code == 0, 'CLI failed graceful shutdown'

    def participant(self):
        return control(self.url, self.token, '/_simulator/v1/access', {'Principal': 'storage-reader'})['AccessToken']


def expect_status(status, operation):
    try:
        operation()
    except Exception as error:
        actual = getattr(error, 'status_code', None)
        if actual is None:
            actual = getattr(error, 'code', None)
            if callable(actual):
                actual = actual()
        if actual != status:
            raise UnexpectedHTTPStatus(status, actual, error) from None
    else:
        raise AssertionError(f'Expected HTTP {status}; request succeeded')


def gcp_client(team, token):
    from google.auth.credentials import AnonymousCredentials
    from google.auth.transport.requests import AuthorizedSession
    from google.cloud import storage

    credentials = AnonymousCredentials()
    # These are local simulator tokens, not refreshable Google OAuth credentials.
    # The default AuthorizedSession refreshes on 401 and AnonymousCredentials
    # then raises InvalidOperation, hiding the original HTTP denial. Use the
    # official transport with refresh disabled; its serialization/error parsing
    # stay unchanged. Client's documented _http injection is version-pinned here.
    session = AuthorizedSession(credentials, refresh_status_codes=(), max_refresh_attempts=0)
    return storage.Client(project=PROJECT, credentials=credentials, _http=session,
                          client_options={'api_endpoint': team.url + '/_simulator/providers/gcp'},
                          extra_headers={'X-Simulator-Token': token} if token else {})


def documented_clients(team):
    """Run the example of docs/gcp-storage.md as it is, but for the port.

    The google-api-python-client of the example is the only one here, so that
    nothing but the documented code authenticates its requests.
    """
    text = (Path(__file__).resolve().parents[2] / 'docs/gcp-storage.md').read_text(encoding='utf-8')
    code = text.split('## Official clients', 1)[1].split('```python\n', 1)[1].split('```', 1)[0]
    assert code.count('http://127.0.0.1:4566/') == 1
    names, printed = {}, io.StringIO()
    os.environ['SIMULATOR_TOKEN'] = team.token
    try:
        with contextlib.redirect_stdout(printed):
            exec(compile(code.replace('http://127.0.0.1:4566/', team.url + '/'), 'gcp-storage.md', 'exec'), names)
    finally:
        del os.environ['SIMULATOR_TOKEN']
    assert printed.getvalue() == "['large.txt', 'notes.txt']\n"
    names['client'].bucket('practice').delete(force=True, timeout=3)
    names['client'].close()
    return names['service']


LARGE = bytes(range(256)) * 1100 * 2  # more than two parts of 256 KiB
PART = 256 << 10


def gcp_clients(team):
    """Both official clients; returns one and an upload that the restart interrupts."""
    from googleapiclient.http import MediaInMemoryUpload, MediaIoBaseDownload, MediaIoBaseUpload

    api = documented_clients(team)
    buckets, objects = api.buckets(), api.objects()
    assert buckets.insert(project=PROJECT, body={'name': 'sdk-clients'}).execute()['name'] == 'sdk-clients'
    assert buckets.get(bucket='sdk-clients').execute()['metageneration'] == '1'
    assert len(buckets.list(project=PROJECT, prefix='sdk-clients').execute()['items']) == 1
    simple = objects.insert(bucket='sdk-clients', name='dir/simple',
                            media_body=MediaInMemoryUpload(b'0123456789', 'text/plain')).execute()
    objects.insert(bucket='sdk-clients', body={'name': 'dir/multipart', 'metadata': {'kept': 'v', 'gone': 'v'}},
                   media_body=MediaInMemoryUpload(b'multipart', 'text/plain')).execute()
    patched = objects.patch(bucket='sdk-clients', object='dir/multipart', ifMetagenerationMatch='1',
                            body={'metadata': {'gone': None}}).execute()
    assert patched['metadata'] == {'kept': 'v'} and patched['metageneration'] == '2'
    copied = objects.copy(sourceBucket='sdk-clients', sourceObject='dir/multipart', destinationBucket='sdk-clients',
                          destinationObject='dir/copy', body={}).execute()
    assert copied['metadata'] == {'kept': 'v'} and copied['md5Hash'] == patched['md5Hash']
    rewritten = objects.rewrite(sourceBucket='sdk-clients', sourceObject='dir/simple', destinationBucket='sdk-clients',
                                destinationObject='rewritten', body={}).execute()
    assert rewritten['done'] is True and rewritten['objectSize'] == '10'
    assert rewritten['resource']['md5Hash'] == simple['md5Hash']
    # What was read can be sent back: the checksums and the ETag are those of 'dir/copy'.
    whole = objects.copy(sourceBucket='sdk-clients', sourceObject='dir/simple', destinationBucket='sdk-clients',
                         destinationObject='dir/copy', body=copied).execute()
    assert whole['metadata'] == {'kept': 'v'} and whole['md5Hash'] == simple['md5Hash']
    assert objects.patch(bucket='sdk-clients', object='dir/copy', body={**whole, 'metadata': None}).execute()['metadata'] == {}
    expect_status(400, objects.patch(bucket='sdk-clients', object='dir/copy', body={'storageClass': 'NEARLINE'}).execute)
    assert objects.get(bucket='sdk-clients', object='rewritten', fields='name,size').execute() == {
        'name': 'rewritten', 'size': '10'}
    assert objects.list(bucket='sdk-clients', delimiter='/').execute()['prefixes'] == ['dir/']

    def upload(name):
        return objects.insert(bucket='sdk-clients', name=name, media_body=MediaIoBaseUpload(
            io.BytesIO(LARGE), 'application/octet-stream', chunksize=PART, resumable=True))
    request, stored = upload('resumable'), None
    while stored is None:
        _, stored = request.next_chunk()
    assert stored['size'] == str(len(LARGE)) and stored['md5Hash'] == base64.b64encode(hashlib.md5(LARGE).digest()).decode()
    received = io.BytesIO()
    download, done = MediaIoBaseDownload(received, objects.get_media(bucket='sdk-clients', object='resumable'),
                                         chunksize=200_000), False
    while not done:
        _, done = download.next_chunk()
    assert received.getvalue() == LARGE
    expect_status(501, objects.compose(destinationBucket='sdk-clients', destinationObject='x', body={}).execute)
    expect_status(501, objects.update(bucket='sdk-clients', object='rewritten', body={}).execute)
    expect_status(400, objects.patch(bucket='sdk-clients', object='rewritten', body={'cacheControl': 'x'}).execute)
    batch = api.new_batch_http_request()
    batch.add(buckets.get(bucket='sdk-clients'))
    expect_status(501, batch.execute)

    client = gcp_client(team, team.token)
    bucket = client.bucket('sdk-clients')
    assert bucket.exists(timeout=3) and client.lookup_bucket('sdk-missing', timeout=3) is None
    blob = bucket.blob('streamed')
    blob.metadata = {'a': '1'}
    blob.upload_from_file(io.BytesIO(LARGE), content_type='text/plain', timeout=3)  # unknown size: resumable
    assert blob.download_as_bytes(timeout=3) == LARGE and blob.metageneration == 1
    assert blob.download_as_bytes(start=5, end=9, timeout=3) == LARGE[5:10]
    blob.chunk_size = PART
    assert blob.download_as_bytes(timeout=3) == LARGE
    blob.metadata = {'b': '2'}
    blob.patch(timeout=3)
    assert blob.metageneration == 2 and bucket.get_blob('streamed', timeout=3).metadata['b'] == '2'
    copy = bucket.copy_blob(blob, bucket, 'copied', timeout=3)
    assert copy.metadata == blob.metadata and copy.content_type == 'text/plain'
    assert bucket.rename_blob(copy, 'renamed', timeout=3).exists(timeout=3) and not copy.exists(timeout=3)
    # A blob that was uploaded, rewritten or loaded sends all that it knows of itself.
    again = bucket.blob('rewritten-again')
    again.upload_from_string('replaced', timeout=3)
    for source in (blob, bucket.blob('rewritten'), blob):
        source.reload(timeout=3)
        assert again.rewrite(source, timeout=3) == (None, source.size, source.size)
        assert again.md5_hash == source.md5_hash and again.size == source.size
    for load in (again.reload, again.download_as_bytes):  # a download keeps the headers of the answer
        load(timeout=3)
        again.update_storage_class('STANDARD', timeout=3)
    again.reload(timeout=3)
    again.patch(timeout=3)
    assert again.md5_hash == blob.md5_hash and again.metageneration == 2
    again.storage_class = 'NEARLINE'
    expect_status(400, lambda: again.patch(timeout=3))
    again.reload(timeout=3)
    again.cache_control = 'max-age=60'
    expect_status(400, lambda: again.rewrite(blob, timeout=3))
    with bucket.blob('empty').open('wb') as stream:
        stream.write(b'')
    assert bucket.blob('empty').download_as_bytes(timeout=3) == b''
    expect_status(501, lambda: bucket.blob('x').compose([blob], timeout=3))
    expect_status(501, lambda: bucket.get_iam_policy(timeout=3))
    reader = gcp_client(team, team.participant())
    for refused in (lambda: reader.bucket('sdk-clients').blob('missing').patch(timeout=3),
                    lambda: reader.bucket('sdk-clients').copy_blob(blob, bucket, 'x', timeout=3),
                    lambda: reader.bucket('sdk-clients').blob('x').create_resumable_upload_session(timeout=3),
                    lambda: reader.bucket('sdk-missing').exists(timeout=3)):
        expect_status(403, refused)
    client.close(); reader.close()
    interrupted = upload('interrupted')
    status, response = interrupted.next_chunk()
    assert response is None and status.resumable_progress == PART
    # The URL of an upload is no credential.
    expect_status(401, lambda: urllib.request.urlopen(urllib.request.Request(
        interrupted.resumable_uri, method='PUT', headers={'Content-Range': 'bytes */*'}), timeout=3))
    return objects, interrupted


def gcp_finish_clients(team, objects, interrupted):
    response, broken = None, 0
    while response is None:
        try:
            _, response = interrupted.next_chunk()
        except ConnectionError:  # of the stopped process; the client then asks how much was received
            broken += 1
            assert broken < 3
    assert objects.get_media(bucket='sdk-clients', object='interrupted').execute() == LARGE
    assert objects.get(bucket='sdk-clients', object='dir/multipart').execute()['metageneration'] == '2'
    objects.delete(bucket='sdk-clients', object='interrupted', ifGenerationMatch=response['generation']).execute()
    client = gcp_client(team, team.token)
    client.bucket('sdk-clients').delete(force=True, timeout=3)
    client.close()


def azure_client(team, token):
    from azure.storage.blob import BlobServiceClient
    def hook(request):
        parsed = urlsplit(request.http_request.url)
        assert parsed.hostname == '127.0.0.1' and parsed.port == team.port
        if token:
            request.http_request.headers['X-Simulator-Token'] = token
    return BlobServiceClient(
        account_url=team.url + '/_simulator/providers/azure/' + ACCOUNT,
        credential=None, api_version='2023-11-03', raw_request_hook=hook,
        retry_total=0, connection_timeout=3, read_timeout=3)


def azure_sdk_key_contract():
    """Inspect real SDK + Requests preparation without sending any request.

    Unexpected normalization fails acceptance; exclusions are not discovered and
    silently applied. If the pinned SDK changes, review this contract explicitly.
    """
    from azure.storage.blob import BlobServiceClient
    from requests import Request

    prefix = f'/_simulator/providers/azure/{ACCOUNT}/sdk-exact/'
    excluded = []
    with local_network_only(set()), BlobServiceClient(
            account_url=f'http://127.0.0.1:1/_simulator/providers/azure/{ACCOUNT}',
            credential=None, api_version='2023-11-03') as service:
        for key in KEYS:
            client = service.get_blob_client('sdk-exact', key)
            prepared = Request('PUT', client.url).prepare()
            parsed = urlsplit(prepared.url)
            assert parsed.hostname == '127.0.0.1' and parsed.port == 1
            path = unquote(parsed.path)
            assert path.startswith(prefix), 'SDK changed the provider/container route'
            actual_key = path[len(prefix):]
            expected_key = AZURE_NORMALIZED_KEYS.get(key, key)
            assert actual_key == expected_key, 'Unexpected SDK key normalization'
            if key in AZURE_NORMALIZED_KEYS:
                assert actual_key != key
                excluded.append({
                    'provider': 'azure', 'key': key, 'prepared_key': actual_key,
                    'reason': 'Requests PreparedRequest normalizes literal dot path segments before HTTP transfer',
                })
    assert len(excluded) == 2 and len(AZURE_KEYS) + len(excluded) == len(KEYS)
    return excluded


def gcp_create(team, label):
    c = gcp_client(team, team.token)
    for name, location in (('sdk-exact-us', 'US'), ('sdk-exact-eu', 'EU')):
        bucket = c.create_bucket(name, location=location, timeout=3, retry=None)
        bucket.reload(projection='noAcl', timeout=3, retry=None)
        assert bucket.location == location
    b = c.bucket('sdk-exact-us')
    for key in KEYS:
        value = (label + ':' + key).encode()
        blob = b.blob(key)
        blob.upload_from_string(value, content_type='application/octet-stream',
                                if_generation_match=0, checksum='md5', timeout=3, retry=None)
        assert blob.md5_hash == base64.b64encode(hashlib.md5(value).digest()).decode()
    probe = b.blob(KEYS[0]); probe.reload(projection='noAcl', timeout=3, retry=None)
    generation = int(probe.generation)
    expect_status(412, lambda: probe.upload_from_string(b'forbidden', if_generation_match=0,
                                                       checksum='md5', timeout=3, retry=None))
    probe = b.blob(KEYS[0]); probe.reload(projection='noAcl', timeout=3, retry=None)
    assert int(probe.generation) == generation
    probe = b.blob(KEYS[0])
    probe.upload_from_string((label + ':' + KEYS[0]).encode(), if_generation_match=generation,
                             checksum='md5', timeout=3, retry=None)
    assert int(probe.generation) > generation
    expect_status(412, lambda: b.blob(KEYS[0]).delete(if_generation_match=generation, timeout=3, retry=None))
    reader = gcp_client(team, team.participant())
    expect_status(403, lambda: reader.bucket('sdk-exact-us').blob('reader-write').upload_from_string(
        b'denied', checksum='md5', timeout=3, retry=None))
    expect_status(401, lambda: bounded_items(gcp_client(team, '').list_buckets(timeout=3, retry=None)))
    c.close(); reader.close()


def gcp_verify_delete(team, label):
    c = gcp_client(team, team.token); b = c.bucket('sdk-exact-us')
    assert set(x.name for x in bounded_items(b.list_blobs(projection='noAcl', page_size=2, timeout=3, retry=None))) == set(KEYS)
    for key in KEYS:
        blob = b.blob(key)
        assert blob.download_as_bytes(checksum='md5', timeout=3, retry=None) == (label + ':' + key).encode()
        blob = b.blob(key)
        blob.reload(projection='noAcl', timeout=3, retry=None)
        b.blob(key).delete(if_generation_match=int(blob.generation), timeout=3, retry=None)
        expect_status(404, lambda: b.blob(key).download_as_bytes(timeout=3, retry=None))
    b.delete(timeout=3, retry=None); c.bucket('sdk-exact-eu').delete(timeout=3, retry=None)
    assert bounded_items(c.list_buckets(timeout=3, retry=None)) == []
    c.close()


def azure_create(team, label):
    from azure.core import MatchConditions
    from azure.storage.blob import ContentSettings
    with azure_client(team, team.token) as service:
        container = service.create_container('sdk-exact')
        for key in AZURE_KEYS:
            value = (label + ':' + key).encode()
            container.get_blob_client(key).upload_blob(
                value, overwrite=False, content_settings=ContentSettings(
                    content_type='application/octet-stream', content_md5=hashlib.md5(value).digest()))
        probe = container.get_blob_client(KEYS[0]); before = probe.get_blob_properties()
        expect_status(412, lambda: probe.upload_blob(b'forbidden', overwrite=True,
                      etag='"not-current"', match_condition=MatchConditions.IfNotModified))
        assert probe.get_blob_properties().etag == before.etag
        probe.upload_blob((label + ':' + KEYS[0]).encode(), overwrite=True, etag=before.etag,
                          match_condition=MatchConditions.IfNotModified,
                          content_settings=ContentSettings(content_type='application/octet-stream',
                          content_md5=hashlib.md5((label + ':' + KEYS[0]).encode()).digest()))
        assert probe.get_blob_properties().etag != before.etag
        expect_status(412, lambda: probe.delete_blob(etag=before.etag,
                      match_condition=MatchConditions.IfNotModified))
    with azure_client(team, team.participant()) as reader:
        expect_status(403, lambda: reader.get_blob_client('sdk-exact', 'reader-write').upload_blob(b'denied'))
    with azure_client(team, '') as anonymous:
        expect_status(401, lambda: bounded_items(anonymous.list_containers()))


def azure_verify_delete(team, label):
    from azure.core import MatchConditions
    with azure_client(team, team.token) as service:
        container = service.get_container_client('sdk-exact')
        assert set(x.name for x in bounded_items(container.list_blobs(results_per_page=2))) == set(AZURE_KEYS)
        for key in AZURE_KEYS:
            blob = container.get_blob_client(key); properties = blob.get_blob_properties()
            # Keep the real SDK Range request on the native bounded-range path.
            # Any compatibility failure must fail this test, without stripping
            # headers or substituting raw HTTP for the SDK operation.
            data = blob.download_blob(max_concurrency=1).readall()
            assert data == (label + ':' + key).encode()
            assert bytes(properties.content_settings.content_md5) == hashlib.md5(data).digest()
            blob.delete_blob(etag=properties.etag, match_condition=MatchConditions.IfNotModified)
            expect_status(404, blob.get_blob_properties)
        container.delete_container()
        assert bounded_items(service.list_containers()) == []


def run(binary, selected):
    versions = require_sdks(selected)  # before processes, sockets, or network
    excluded = []
    if 'azure' in selected:
        with acceptance_phase('azure:official-sdk-key-preparation'):
            excluded = azure_sdk_key_contract()
    with tempfile.TemporaryDirectory(prefix='sdk-two-teams-') as directory:
        ports = []
        for _ in range(2):
            with socket.socket() as sock:
                sock.bind(('127.0.0.1', 0)); ports.append(sock.getsockname()[1])
        assert len(set(ports)) == 2, 'Port collision: retry whole harness, not assertions'
        teams = []
        for index, port in enumerate(ports):
            path = Path(directory) / str(index); path.mkdir()
            teams.append(Team(binary, path, port))
        with local_network_only(set(ports)):
            try:
                for index, team in enumerate(teams):
                    with acceptance_phase(f'cli:start:team-{index}'):
                        team.start()
                for provider in selected:
                    factory = gcp_client if provider == 'gcp' else azure_client
                    for index, (own, other) in enumerate(((teams[0], teams[1]), (teams[1], teams[0]))):
                        with acceptance_phase(f'{provider}:cross-team-token:team-{index}'):
                            client = factory(other, own.token)
                            try:
                                if provider == 'gcp':
                                    expect_status(401, lambda: bounded_items(client.list_buckets(timeout=3, retry=None)))
                                else:
                                    expect_status(401, lambda: bounded_items(client.list_containers()))
                            finally:
                                client.close()
                    create = gcp_create if provider == 'gcp' else azure_create
                    for index, team in enumerate(teams):
                        with acceptance_phase(f'{provider}:create-and-conditions:team-{index}'):
                            create(team, f'team-{index}')
                interrupted = []
                if 'gcp' in selected:
                    for index, team in enumerate(teams):
                        with acceptance_phase(f'gcp:official-clients:team-{index}'):
                            interrupted.append(gcp_clients(team))
                tokens = [team.token for team in teams]
                for index, team in enumerate(teams):
                    with acceptance_phase(f'cli:stop:team-{index}'):
                        team.stop()
                for index, team in enumerate(teams):
                    with acceptance_phase(f'cli:restart:team-{index}'):
                        team.start()
                        assert team.token == tokens[index]
                for index, upload in enumerate(interrupted):
                    with acceptance_phase(f'gcp:interrupted-upload:team-{index}'):
                        gcp_finish_clients(teams[index], *upload)
                for provider in selected:
                    verify = gcp_verify_delete if provider == 'gcp' else azure_verify_delete
                    for index, team in enumerate(teams):
                        with acceptance_phase(f'{provider}:persisted-read-and-cleanup:team-{index}'):
                            verify(team, f'team-{index}')
            finally:
                failures = []
                for team in teams:
                    try: team.stop()
                    except Exception as error: failures.append(type(error).__name__)
                if failures: raise AssertionError('Process cleanup failed: ' + ','.join(failures))
    return {'providers': selected, 'sdkVersions': versions, 'result': 'PASS',
            'exact_key_cases_per_team': {provider: len(KEYS if provider == 'gcp' else AZURE_KEYS)
                                         for provider in selected},
            'excluded_sdk_key_cases': excluded,
            'two_cli_processes': True, 'restart_persistence': True,
            'conditional_writes_and_deletes': True, 'checksums_and_exact_bytes': True,
            'missing_cross_team_and_nonowner_denial': True, 'cleanup': 'DELETED'}


if __name__ == '__main__':
    if not __debug__:
        raise SystemExit('Acceptance requires enabled assertions; do not use -O')
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--binary', type=Path, required=True)
    parser.add_argument('--provider', choices=('gcp', 'azure', 'both'), default='both')
    args = parser.parse_args()
    selected = ['gcp', 'azure'] if args.provider == 'both' else [args.provider]
    def deadline_expired(*_):
        raise TimeoutError('Whole acceptance exceeded fixed 300s')
    signal.signal(signal.SIGALRM, deadline_expired)
    signal.alarm(300)
    try:
        result = run(args.binary.resolve(strict=True), selected)
    except MissingSDK as error:
        print(json.dumps({'result': 'FAIL/NOT-RUN', 'missingOfficialSDKs': error.packages}))
        raise SystemExit(2) from None
    except AcceptanceFailure as error:
        print(json.dumps({'result': 'FAIL/NOT-ACCEPTED', 'phase': error.phase,
                          'errorType': error.error_type, 'source': error.source,
                          'http_status_failure': error.status_failure}))
        raise SystemExit(1) from None
    except Exception as error:
        # SDK exception strings may contain request headers or response data.
        # Keep failure visible while withholding potentially sensitive details.
        print(json.dumps({'result': 'FAIL/NOT-ACCEPTED', 'errorType': type(error).__name__}))
        raise SystemExit(1) from None
    signal.alarm(0)
    print(json.dumps(result))
