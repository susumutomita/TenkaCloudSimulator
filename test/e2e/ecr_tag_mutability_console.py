"""Authenticated, served ECR tag-settings Console against the native ECR SDK.

Use scripts/requirements-test.txt and an independently verified candidate:
  SIMULATOR_BINARY=/absolute/path/to/simulator \
  SIMULATOR_BINARY_SHA256=<binary digest> CONSOLE_SHA256=<embedded app.js digest> \
  python test/e2e/ecr_tag_mutability_console.py

CHROMIUM_EXECUTABLE may name a provisioned Chromium; the browser sandbox
stays enabled. The CLI owns one fresh loopback listener, token and SQLite DB.
No real ECR, host credential/config loading, simulated API responses, or
image push/pull are part of this witness.
"""
from contextlib import ExitStack, contextmanager
import hashlib
from http.client import HTTPConnection
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile
import time
from urllib.parse import parse_qs, urlsplit

from boto3 import Session
from botocore.config import Config
from botocore.exceptions import ClientError
from botocore.session import Session as BotocoreSession
from playwright.sync_api import expect, sync_playwright

EAST, WEST = 'us-east-1', 'us-west-2'
ACCOUNT = '000000000000'
NAME, SIBLING = 'fixture/tag-settings', 'fixture/sibling'
CONSOLE = '/_simulator/console/'
ASSET = CONSOLE + 'app.js'
CAPABILITIES = '/_simulator/v1/capabilities'
SETTINGS = '/_simulator/v1/ecr/tag-mutability'
ECR_TARGET = 'AmazonEC2ContainerRegistry_V20150921.'
FILTERS = [{'filterType': 'WILDCARD', 'filter': 'preview-*'}]
EDIT = 'Edit image tag immutability'
REFRESH = 'Refresh tag settings'
SAVED = 'Setting saved and verified.'
STALE = 'The settings changed and this edit was discarded. Refresh tag settings, then reopen the editor.'


def supplied_digest(name):
    value = os.environ.get(name, '')
    assert re.fullmatch(r'[a-f0-9]{64}', value), f'{name} must be an independently verified digest'
    return value


@contextmanager
def running(binary, expected):
    with tempfile.TemporaryDirectory(prefix='ecr-conditional-console-') as temp:
        directory = Path(temp)
        executable, token_path = directory / 'simulator', directory / 'operator-token'
        shutil.copyfile(binary, executable)
        with executable.open('rb') as source:
            assert hashlib.file_digest(source, 'sha256').hexdigest() == expected, 'wrong binary artifact'
        executable.chmod(0o700)
        database = directory / 'fixture.sqlite'
        with (directory / 'startup.log').open('w+b') as log:
            process = subprocess.Popen([
                str(executable), '--listen', '127.0.0.1:0', '--state', str(database), '--token-file', str(token_path),
            ], cwd=directory, env={'PATH': '/nonexistent', 'HOME': temp, 'TMPDIR': temp, 'TZ': 'UTC'},
                stdin=subprocess.DEVNULL, stdout=log, stderr=subprocess.STDOUT)
            try:
                deadline = time.monotonic() + 30
                origin, port = None, None
                while time.monotonic() < deadline:
                    assert process.poll() is None, 'standalone exited before readiness'
                    if origin is None:
                        with (directory / 'startup.log').open('rb') as emitted:
                            match = re.search(rb'^AWS simulation endpoint (http://127\.0\.0\.1:([0-9]+))\r?$', emitted.read(16384), re.M)
                        if match:
                            origin, port = match[1].decode('ascii'), int(match[2])
                            assert 1 <= port <= 65535 and port not in (80, 443), 'not an owned numeric listener'
                    if origin and token_path.is_file():
                        assert not token_path.is_symlink() and token_path.stat().st_mode & 0o077 == 0
                        token = token_path.read_text(encoding='ascii').strip()
                        assert re.fullmatch(r'[a-f0-9]{64}', token), 'unexpected synthetic operator-token format'
                        conn = HTTPConnection('127.0.0.1', port, timeout=1)
                        try:
                            conn.request('GET', '/_simulator/health', headers={'X-Simulator-Token': token})
                            ready = conn.getresponse().status == 200
                        except OSError:
                            ready = False
                        finally:
                            conn.close()
                        if ready:
                            assert database.is_file() and not database.is_symlink()
                            break
                    time.sleep(.05)
                else:
                    raise AssertionError('standalone did not become ready on its actual loopback port')
                yield origin, token
            finally:
                if process.poll() is None:
                    process.terminate()
                try:
                    assert process.wait(timeout=10) == 0, 'standalone did not exit cleanly'
                except subprocess.TimeoutExpired:
                    process.kill()
                    process.wait(timeout=5)
                    raise AssertionError('standalone required forced termination') from None


def sdk_session():
    wire = BotocoreSession()
    config = wire.get_component('config_store')
    for key, value in {'profile': None, 'config_file': os.devnull, 'credentials_file': os.devnull}.items():
        config.set_config_variable(key, value)
    return Session(botocore_session=wire)


def sdk_client(session, origin, token, region):
    client = session.client('ecr', endpoint_url=origin, region_name=region,
                            aws_access_key_id='TCSIMECRFIXTURE', aws_secret_access_key='local-fixture-only',
                            config=Config(proxies={}, retries={'total_max_attempts': 1}, connect_timeout=3, read_timeout=8))

    # ECR uses the documented dummy local SDK key plus the operator token;
    # it is not part of the separate STS signed-catalog capability.
    def authorize(request, **_):
        assert request.url == origin + '/' and request.method == 'POST'
        request.headers.add_header('X-Simulator-Token', token)

    def before_send(request, **_):
        assert request.url == origin + '/' and request.method == 'POST', 'SDK left the owned loopback root'
        headers = {key.lower(): value for key, value in request.headers.items()}
        assert 'x-simulator-token' in headers and 'authorization' in headers
        assert not {'cookie', 'origin', 'x-amz-security-token', 'x-simulator-principal', 'if-match'} & headers.keys()
        action = headers['x-amz-target']
        if isinstance(action, bytes):
            action = action.decode('ascii')
        assert action.startswith(ECR_TARGET)
        assert action.removeprefix(ECR_TARGET) in {'CreateRepository', 'DeleteRepository', 'DescribeRepositories',
                                                  'ListTagsForResource', 'PutImageTagMutability'}

    client.meta.events.register('before-sign.ecr', authorize)
    client.meta.events.register('before-send.ecr', before_send)
    return client


def native(operation, **fields):
    result = operation(**fields)
    meta = result['ResponseMetadata']
    assert meta['HTTPStatusCode'] == 200 and meta.get('RetryAttempts', 0) == 0
    assert 'etag' not in meta['HTTPHeaders'], 'ordinary native ECR exposed a private revision'
    return result


def arn(region, name=NAME):
    return f'arn:aws:ecr:{region}:{ACCOUNT}:repository/{name}'


def describe(sdk, region, name=NAME):
    rows = native(sdk.describe_repositories, registryId=ACCOUNT, repositoryNames=[name])['repositories']
    assert len(rows) == 1 and rows[0]['repositoryArn'] == arn(region, name)
    return rows[0]


def snapshot(sdk, region, name=NAME):
    repository = describe(sdk, region, name)
    tags = native(sdk.list_tags_for_resource, resourceArn=repository['repositoryArn'])['tags']
    return repository, tags


def remove(sdk, name):
    native(sdk.delete_repository, registryId=ACCOUNT, repositoryName=name)
    try:
        sdk.describe_repositories(registryId=ACCOUNT, repositoryNames=[name])
    except ClientError as error:
        assert error.response['Error']['Code'] == 'RepositoryNotFoundException'
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == 400
    else:
        raise AssertionError('native repository cleanup did not remove the row')


def choose_repository(page, name=NAME):
    page.get_by_role('button', name=re.compile(r'^Catalog service')).click()
    page.get_by_role('option', name=re.compile(r'^Amazon Elastic Container Registry(?:\s|$)')).click()
    page.get_by_role('link', name=name, exact=True).click()
    expect(page.get_by_role('heading', level=1, name=name, exact=True)).to_be_visible()


def settings_response(response, method):
    return urlsplit(response.url).path == SETTINGS and response.request.method == method


def check_settings(response, origin, status, *, mode=None, previous_tag=None):
    request = response.request
    target = urlsplit(request.url)
    assert (target.scheme, target.netloc, target.path, target.fragment) == ('http', urlsplit(origin).netloc, SETTINGS, '')
    selection = {'region': EAST, 'registryId': ACCOUNT, 'repositoryName': NAME, 'repositoryArn': arn(EAST)}
    assert parse_qs(target.query, strict_parsing=True) == {key: [value] for key, value in selection.items()}
    fields = request.all_headers()
    assert 'authorization' not in fields and 'x-simulator-token' not in fields and 'x-amz-target' not in fields
    assert 'x-simulator-region' not in fields and response.status == status
    headers = response.all_headers()
    assert headers.get('content-type') == 'application/json' and headers.get('cache-control') == 'no-store'
    if request.method == 'PUT':
        assert fields.get('origin') == origin and fields.get('if-match') == previous_tag
        assert fields.get('content-type') == 'application/json' and request.post_data_json == {'imageTagMutability': mode}
    else:
        assert request.method == 'GET' and 'if-match' not in fields and request.post_data is None
    if status == 412:
        assert 'etag' not in headers and response.json()['code'] == 'StaleRevision'
        return None
    tag = headers.get('etag', '')
    assert re.fullmatch(r'"ecr-tm-v1\.[A-Za-z0-9_-]{42}[AEIMQUYcgkosw048]"', tag) and tag != previous_tag
    assert response.json() == {**selection, 'imageTagMutability': mode}
    return tag


def named_describe(request, origin):
    return request.url == origin + '/' and request.method == 'POST' and (
        request.headers.get('x-amz-target') == ECR_TARGET + 'DescribeRepositories'
        and request.headers.get('x-simulator-region') == EAST
        and request.post_data_json == {'registryId': ACCOUNT, 'repositoryNames': [NAME]})


def browser_flow(browser, origin, token, bundle_sha, east, west, original, sibling, other):
    with browser.new_context(service_workers='block', viewport={'width': 1440, 'height': 900}) as context:
        outside, errors, requests = [], [], []
        def local(route):
            url = urlsplit(route.request.url)
            if (url.scheme, url.netloc) == ('http', urlsplit(origin).netloc):
                route.continue_()
            else:
                outside.append(route.request.resource_type)
                route.abort()

        context.route('**/*', local)
        page = context.new_page()
        page.set_default_timeout(12_000)
        page.on('pageerror', lambda error: errors.append(type(error).__name__))
        page.on('request', lambda request: requests.append(request))
        with page.expect_response(lambda result: result.url == origin + ASSET and result.status == 200) as script:
            page.goto(origin + CONSOLE)
        assert hashlib.sha256(script.value.body()).hexdigest() == bundle_sha, 'wrong served Console script'
        page.get_by_label('Access token', exact=True).fill(token)
        with page.expect_response(lambda result: result.url == origin + CAPABILITIES) as caps:
            page.get_by_role('button', name='Open sandbox', exact=True).click()
        capability = caps.value
        assert capability.status == 200 and capability.all_headers().get('x-simulator-authentication') == 'required'
        assert capability.json()['services']['catalog']['ecrTagMutabilityProfile'] == 'conditional-v1'
        expect(page).to_have_url(re.compile(re.escape(origin + CONSOLE) + r'(?:#.*)?$'))
        page.get_by_role('button', name='Services', exact=True).click()
        page.get_by_role('menuitem', name='Service catalog', exact=True).click()
        choose_repository(page)
        expect(page.get_by_role('heading', name='Image tag immutability', exact=True)).to_be_visible()
        expect(page.get_by_text('Saved repository settings only. The simulator does not push or pull images.',
                                    exact=True)).to_be_visible()

        def private_methods():
            return [req.method for req in requests if urlsplit(req.url).path == SETTINGS]

        def edit(selected, desired):
            before = private_methods()
            with page.expect_response(lambda result: settings_response(result, 'GET')) as recv:
                page.get_by_role('button', name=EDIT, exact=True).click()
            tag = check_settings(recv.value, origin, 200, mode=selected.upper())
            dialog = page.get_by_role('dialog', name=EDIT)
            expect(dialog.get_by_role('radio', name=selected, exact=True)).to_be_checked()
            save = dialog.get_by_role('button', name='Save changes', exact=True)
            expect(save).to_be_disabled()
            dialog.get_by_role('radio', name=desired, exact=True).click()
            expect(save).to_be_enabled()
            assert private_methods() == [*before, 'GET']
            return tag, dialog, save

        assert private_methods() == []
        selected, dialog, save = edit('Mutable', 'Immutable')
        pending = []
        def hold_readback(route):
            if named_describe(route.request, origin) and not pending:
                pending.append(route)  # Hold only a real browser request to our exact native read.
            else:
                route.fallback()

        page.route(origin + '/', hold_readback)
        try:
            with page.expect_response(lambda result: settings_response(result, 'PUT')) as saved:
                save.click()
            committed = check_settings(saved.value, origin, 200, mode='IMMUTABLE', previous_tag=selected)
            deadline = time.monotonic() + 5
            while not pending:
                assert time.monotonic() < deadline, 'native readback was not requested'
                page.wait_for_timeout(10)
            expect(page.get_by_text(SAVED, exact=True)).to_have_count(0)
            expect(dialog).to_be_visible()
            # Cloudscape can leave both ordinary and modal-background trigger
            # copies in the DOM. Require that every present copy is locked.
            services = page.get_by_role('button', name='Services', exact=True, include_hidden=True)
            triggers = services.all()
            assert triggers, 'Services trigger was not present during save'
            for trigger in triggers:
                expect(trigger).to_be_disabled()
            with page.expect_response(lambda result: named_describe(result.request, origin)) as native_read:
                pending.pop().continue_()
            assert native_read.value.status == 200 and 'etag' not in native_read.value.all_headers()
            rows = native_read.value.json()['repositories']
            assert len(rows) == 1 and rows[0]['registryId'] == ACCOUNT and rows[0]['repositoryName'] == NAME
            assert rows[0]['repositoryArn'] == arn(EAST) and rows[0]['imageTagMutability'] == 'IMMUTABLE'
            assert 'imageTagMutabilityExclusionFilters' not in rows[0]
        finally:
            for route in pending:
                route.abort()
            page.unroute(origin + '/', hold_readback)
        expect(page.get_by_text(SAVED, exact=True)).to_be_visible()
        expect(dialog).to_have_count(0)
        expect(page.get_by_text('IMMUTABLE', exact=True)).to_be_visible()  # Shared native details also update.
        assert snapshot(east, EAST) == ({**original[0], 'imageTagMutability': 'IMMUTABLE'}, original[1])
        assert snapshot(east, EAST, SIBLING) == sibling and snapshot(west, WEST) == other

        selected, dialog, save = edit('Immutable', 'Mutable')
        assert selected == committed
        # A normal authorized SDK edit changes the same stored settings after
        # the browser selected its revision, making the old draft obsolete.
        native(east.put_image_tag_mutability, registryId=ACCOUNT, repositoryName=NAME,
               imageTagMutability='IMMUTABLE_WITH_EXCLUSION', imageTagMutabilityExclusionFilters=FILTERS)
        exclusive = ({**original[0], 'imageTagMutability': 'IMMUTABLE_WITH_EXCLUSION',
                      'imageTagMutabilityExclusionFilters': FILTERS}, original[1])
        assert snapshot(east, EAST) == exclusive
        with page.expect_response(lambda result: settings_response(result, 'PUT')) as rejected:
            save.click()
        check_settings(rejected.value, origin, 412, mode='MUTABLE', previous_tag=selected)
        expect(page.get_by_text(STALE, exact=True)).to_be_visible()
        expect(dialog).to_have_count(0)
        expect(page.get_by_text(SAVED, exact=True)).to_have_count(0)
        assert private_methods() == ['GET', 'PUT', 'GET', 'PUT'] and snapshot(east, EAST) == exclusive
        page.get_by_role('button', name=REFRESH, exact=True).click()
        expect(page.get_by_text('Immutable with exclusions', exact=True)).to_be_visible()
        expect(page.get_by_text('Tag exclusion settings are read-only here.', exact=True)).to_be_visible()
        expect(page.get_by_role('button', name=EDIT, exact=True)).to_have_count(0)

        page.get_by_role('button', name=EAST, exact=True).click()
        page.get_by_role('menuitem', name=WEST, exact=True).click()
        choose_repository(page)
        expect(page.get_by_text(arn(WEST), exact=True)).to_be_visible()
        expect(page.get_by_text('Mutable', exact=True)).to_be_visible()
        assert snapshot(east, EAST, SIBLING) == sibling and snapshot(west, WEST) == other
        assert not outside and not errors, 'off-origin request or page error'
        assert private_methods() == ['GET', 'PUT', 'GET', 'PUT'], 'unexpected read, retry or unrelated mutation'
        assert all(req.headers.get('x-amz-target') != ECR_TARGET + 'PutImageTagMutability' for req in requests), (
            'the browser fell back to the unconditional native operation')


def run():
    if not __debug__:
        raise RuntimeError('Do not run this acceptance with Python assertions disabled')
    binary_sha, console_sha = supplied_digest('SIMULATOR_BINARY_SHA256'), supplied_digest('CONSOLE_SHA256')
    binary = Path(os.environ['SIMULATOR_BINARY']).resolve(strict=True)
    chromium = os.environ.get('CHROMIUM_EXECUTABLE')
    with running(binary, binary_sha) as (origin, token):
        session = sdk_session()
        with ExitStack() as cleanup:
            east, west = (sdk_client(session, origin, token, region) for region in (EAST, WEST))
            cleanup.callback(east.close)
            cleanup.callback(west.close)
            for sdk, region, name, mode, scan in ((east, EAST, NAME, 'MUTABLE', True),
                                                  (east, EAST, SIBLING, 'IMMUTABLE', False),
                                                  (west, WEST, NAME, 'MUTABLE', False)):
                created = native(sdk.create_repository, registryId=ACCOUNT, repositoryName=name,
                                 imageTagMutability=mode, imageScanningConfiguration={'scanOnPush': scan},
                                 tags=[{'Key': 'Fixture', 'Value': region + '/' + name}])['repository']
                cleanup.callback(remove, sdk, name)
                assert created['repositoryArn'] == arn(region, name)
            original, sibling, other = snapshot(east, EAST), snapshot(east, EAST, SIBLING), snapshot(west, WEST)
            with sync_playwright() as playwright, playwright.chromium.launch(
                    executable_path=chromium, chromium_sandbox=True, args=['--no-proxy-server']) as browser:
                browser_flow(browser, origin, token, console_sha, east, west, original, sibling, other)
    print(json.dumps({'binarySha256': binary_sha, 'servedConsoleSha256': console_sha,
                      'browser': 'Chromium', 'exactConditionalWrites': 2, 'statuses': [200, 412],
                      'nativeReadback': True, 'untouchedRepositories': 2, 'nativeCleanup': 3}, sort_keys=True))


if __name__ == '__main__':
    run()
