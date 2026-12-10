"""S3 bucket default storage class through the oldest SDK that has both operations.

Run with test/e2e/requirements-s3-default-storage-class.txt in a separate
virtual environment; the repository-wide SDK pins stay unchanged. Every request
targets two owned loopback simulator processes. No real AWS credentials or calls.
"""
import json
import os
import signal
import socket
import subprocess
import sys
import tempfile
import time
from pathlib import Path
from urllib.parse import urlsplit
import urllib.request

import boto3
import botocore
from botocore.config import Config
from botocore.exceptions import ClientError

BINARY = Path(os.environ.get('SIMULATOR_BINARY', 'dist/tenkacloud-simulator')).resolve()
OLDEST = '1.44.14'  # botocore 1.44.13 has neither operation; 1.44.14 has both.
OPERATIONS = {'GetBucketDefaultStorageClass', 'PutBucketDefaultStorageClass'}


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


class Team:
    def __init__(self, directory):
        self.directory = Path(directory)
        self.directory.mkdir()
        with socket.socket() as listener:
            listener.bind(('127.0.0.1', 0))
            self.port = listener.getsockname()[1]
        self.endpoint = f'http://127.0.0.1:{self.port}'
        self.token_file = self.directory / 'operator-token'
        self.process = None
        self.token = None

    def start(self):
        self.process = subprocess.Popen(
            [str(BINARY), '--listen', f'127.0.0.1:{self.port}', '--state', str(self.directory / 'state.sqlite'),
             '--token-file', str(self.token_file)],
            cwd=self.directory, env={**os.environ, 'PATH': '/nonexistent'},
            stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)
        deadline = time.monotonic() + 25
        while time.monotonic() < deadline:
            assert self.process.poll() is None, 'owned simulator exited before readiness'
            if self.token_file.exists():
                self.token = self.token_file.read_text().strip()
                try:
                    self.call('GET', '/_simulator/health')
                    return
                except OSError:
                    pass
            time.sleep(0.05)
        raise AssertionError('owned simulator did not become ready')

    def stop(self):
        if self.process is None:
            return
        process, self.process = self.process, None
        if process.poll() is None:
            process.send_signal(signal.SIGTERM)
        process.communicate(timeout=10)
        assert process.returncode == 0, 'owned simulator shutdown failed'

    def call(self, method, path, body=None):
        request = urllib.request.Request(self.endpoint + path, method=method,
            data=None if body is None else json.dumps(body).encode(),
            headers={'X-Simulator-Token': self.token, 'Content-Type': 'application/json'})
        with urllib.request.build_opener(NoRedirect()).open(request, timeout=5) as response:
            return json.loads(response.read() or b'null')

    def client(self, token=None, region='us-east-1'):
        c = boto3.client('s3', endpoint_url=self.endpoint, region_name=region,
            aws_access_key_id='TCSIMSTORAGECLASS', aws_secret_access_key='dummy-local-only',
            config=Config(s3={'addressing_style': 'path'}, retries={'max_attempts': 0},
                          request_checksum_calculation='when_required', response_checksum_validation='when_required'))
        owned = urlsplit(self.endpoint)

        def sign(request, **_):
            target = urlsplit(request.url)
            assert (target.scheme, target.netloc) == (owned.scheme, owned.netloc), 'request left the owned simulator'
            request.headers.add_header('X-Simulator-Token', token or self.token)
        c.meta.events.register('before-sign.s3', sign)
        return c


def refused(code, operation, **args):
    try:
        operation(**args)
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response['Error']
    else:
        raise AssertionError('expected ' + code)


def classes(sdk, bucket):
    head = {o['Key']: sdk.head_object(Bucket=bucket, Key=o['Key']).get('StorageClass', 'STANDARD')
            for o in sdk.list_objects_v2(Bucket=bucket).get('Contents', [])}
    listed = {o['Key']: o['StorageClass'] for o in sdk.list_objects_v2(Bucket=bucket).get('Contents', [])}
    latest = {v['Key']: v['StorageClass'] for v in sdk.list_object_versions(Bucket=bucket).get('Versions', []) if v['IsLatest']}
    assert head == listed == latest, (head, listed, latest)
    return listed


def console(team, sdk, bucket):
    """Read and edit the same saved setting in the Properties tab at two widths."""
    from playwright.sync_api import sync_playwright, expect
    reports = Path(os.environ.get('SIMULATOR_REPORTS', 'reports')).resolve()
    reports.mkdir(parents=True, exist_ok=True)
    outside, errors, writes = [], [], []
    with sync_playwright() as playwright:
        browser = playwright.chromium.launch(executable_path=os.environ['CHROMIUM_EXECUTABLE'], args=['--no-sandbox'])
        try:
            context = browser.new_context(viewport={'width': 1440, 'height': 1000})
            page = context.new_page()
            page.on('pageerror', lambda error: errors.append(str(error)))

            def local(route):
                target = urlsplit(route.request.url)
                if target.netloc != urlsplit(team.endpoint).netloc:
                    outside.append(route.request.url); route.abort()
                    return
                if route.request.method == 'PUT' and target.query == 'default-storage-class':
                    writes.append(route.request.post_data)
                route.continue_()
            context.route('**/*', local)
            page.goto(team.endpoint + '/_simulator/console/')
            page.get_by_label('Access token', exact=True).fill(team.token)
            page.get_by_role('button', name='Open sandbox', exact=True).click()
            page.get_by_role('button', name='Services', exact=True).click()
            page.get_by_role('menuitem', name='S3', exact=True).click()
            page.get_by_role('link', name=bucket, exact=True).click()
            page.get_by_role('tab', name='Properties', exact=True).click()
            section = page.get_by_role('region', name='Default storage class', exact=True)
            expect(section.get_by_role('button', name='Edit default storage class', exact=True)).to_be_enabled()
            # Existing console checks open versioning with the tab's only plain Edit button.
            expect(page.get_by_role('button', name='Edit', exact=True)).to_have_count(1)
            expect(section.get_by_text('Intelligent-Tiering (INTELLIGENT_TIERING)', exact=True)).to_be_visible()
            page.screenshot(path=str(reports / 's3-default-storage-class-1440.png'), full_page=True)
            section.get_by_role('button', name='Edit default storage class', exact=True).click()
            section.get_by_role('radio', name='Standard', exact=True).check()
            with page.expect_response(lambda r: r.request.method == 'GET' and urlsplit(r.url).query == 'default-storage-class') as readback:
                section.get_by_role('button', name='Save changes', exact=True).click()
            assert readback.value.status == 200
            expect(section.get_by_text('Default storage class saved.', exact=True)).to_be_visible()
            expect(section.get_by_text('Standard (STANDARD)', exact=True)).to_be_visible()
            assert sdk.get_bucket_default_storage_class(Bucket=bucket)['DefaultStorageClassConfiguration']['DefaultStorageClass'] == 'STANDARD'
            # An SDK change is what a fresh console read shows.
            sdk.put_bucket_default_storage_class(Bucket=bucket, DefaultStorageClassConfiguration={'DefaultStorageClass': 'INTELLIGENT_TIERING'})
            page.set_viewport_size({'width': 390, 'height': 844})
            page.get_by_role('combobox', name='Language', exact=True).select_option('ja')
            # Leaving the bucket and opening it again mounts a fresh read of the saved setting.
            page.get_by_role('button', name='サービス', exact=True).click()
            page.get_by_role('menuitem', name='S3', exact=True).click()
            page.get_by_role('link', name=bucket, exact=True).click()
            page.get_by_role('tab', name='プロパティ', exact=True).click()
            section = page.get_by_role('region', name='デフォルトのストレージクラス', exact=True)
            expect(section.get_by_text('Intelligent-Tiering (INTELLIGENT_TIERING)', exact=True)).to_be_visible()
            width = page.evaluate('[document.documentElement.scrollWidth, window.innerWidth]')
            assert width[0] <= width[1], width
            page.screenshot(path=str(reports / 's3-default-storage-class-390-ja.png'), full_page=True)
        finally:
            browser.close()
    assert not outside and not errors, (outside, errors)
    assert len(writes) == 1 and 'STANDARD' in writes[0], writes
    return {'writes': len(writes), 'widths': [1440, 390], 'locales': ['en', 'ja']}


def run():
    operations = set(botocore.session.get_session().get_service_model('s3').operation_names)
    assert OPERATIONS <= operations, 'this botocore lacks the default storage class operations'
    assert botocore.__version__ == OLDEST, f'run with the pinned oldest botocore {OLDEST}, not {botocore.__version__}'
    evidence = {'botocore': botocore.__version__, 'boto3': boto3.__version__}
    with tempfile.TemporaryDirectory(prefix='s3-default-class-') as directory:
        a, b = Team(Path(directory) / 'a'), Team(Path(directory) / 'b')
        try:
            a.start(); b.start()
            sdk, peer = a.client(), b.client()
            bucket = 'default-class-bucket'
            sdk.create_bucket(Bucket=bucket)
            peer.create_bucket(Bucket=bucket)
            sdk.put_bucket_versioning(Bucket=bucket, VersioningConfiguration={'Status': 'Enabled'})
            assert sdk.get_bucket_default_storage_class(Bucket=bucket)['DefaultStorageClassConfiguration']['DefaultStorageClass'] == 'STANDARD'
            sdk.put_object(Bucket=bucket, Key='before', Body=b'standard default')
            sdk.put_bucket_default_storage_class(Bucket=bucket, DefaultStorageClassConfiguration={'DefaultStorageClass': 'INTELLIGENT_TIERING'})
            assert sdk.get_bucket_default_storage_class(Bucket=bucket)['DefaultStorageClassConfiguration']['DefaultStorageClass'] == 'INTELLIGENT_TIERING'
            sdk.put_object(Bucket=bucket, Key='inherited', Body=b'omitted class')
            sdk.put_object(Bucket=bucket, Key='override', Body=b'explicit', StorageClass='STANDARD')
            upload = sdk.create_multipart_upload(Bucket=bucket, Key='staged')['UploadId']
            assert sdk.list_multipart_uploads(Bucket=bucket)['Uploads'][0]['StorageClass'] == 'INTELLIGENT_TIERING'
            sdk.put_bucket_default_storage_class(Bucket=bucket, DefaultStorageClassConfiguration={'DefaultStorageClass': 'STANDARD'})
            part = sdk.upload_part(Bucket=bucket, Key='staged', UploadId=upload, PartNumber=1, Body=b'part')['ETag']
            assert sdk.list_parts(Bucket=bucket, Key='staged', UploadId=upload)['StorageClass'] == 'INTELLIGENT_TIERING'
            sdk.complete_multipart_upload(Bucket=bucket, Key='staged', UploadId=upload,
                                          MultipartUpload={'Parts': [{'PartNumber': 1, 'ETag': part}]})
            sdk.put_object(Bucket=bucket, Key='after', Body=b'standard again')
            expected = {'before': 'STANDARD', 'inherited': 'INTELLIGENT_TIERING', 'override': 'STANDARD',
                        'staged': 'INTELLIGENT_TIERING', 'after': 'STANDARD'}
            assert classes(sdk, bucket) == expected
            sdk.put_bucket_default_storage_class(Bucket=bucket, DefaultStorageClassConfiguration={'DefaultStorageClass': 'INTELLIGENT_TIERING'})
            assert classes(sdk, bucket) == expected, 'a default change rewrote existing objects'

            # Invalid, unsupported and unauthorized writes leave the setting as it was.
            refused('InvalidStorageClass', sdk.put_bucket_default_storage_class, Bucket=bucket, DefaultStorageClassConfiguration={'DefaultStorageClass': 'GLACIER'})
            refused('NotImplemented', sdk.put_bucket_default_storage_class, Bucket=bucket,
                    DefaultStorageClassConfiguration={'DefaultStorageClass': 'STANDARD'}, ExpectedBucketOwner='123456789012')
            refused('NoSuchBucket', sdk.get_bucket_default_storage_class, Bucket='absent-bucket')
            a.call('PUT', '/_simulator/v1/iam/principals/class-reader/policy', {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': ['s3:GetBucketDefaultStorageClass', 's3:PutObject', 's3:ListBucket',
                                               's3:GetObject', 's3:ListBucketVersions'], 'Resource': '*'}]})
            reader = a.client(token=a.call('POST', '/_simulator/v1/access', {'Principal': 'class-reader'})['AccessToken'])
            refused('AccessDenied', reader.put_bucket_default_storage_class, Bucket=bucket, DefaultStorageClassConfiguration={'DefaultStorageClass': 'STANDARD'})
            assert reader.get_bucket_default_storage_class(Bucket=bucket)['DefaultStorageClassConfiguration']['DefaultStorageClass'] == 'INTELLIGENT_TIERING'
            reader.put_object(Bucket=bucket, Key='reader', Body=b'inherits without configuration permission')
            assert sdk.head_object(Bucket=bucket, Key='reader')['StorageClass'] == 'INTELLIGENT_TIERING'

            if os.environ.get('CHROMIUM_EXECUTABLE'):
                evidence['console'] = console(a, sdk, bucket)

            # The second team's bucket of the same name is a separate process and database.
            assert peer.get_bucket_default_storage_class(Bucket=bucket)['DefaultStorageClassConfiguration']['DefaultStorageClass'] == 'STANDARD'
            peer.put_object(Bucket=bucket, Key='peer', Body=b'peer')
            assert 'StorageClass' not in peer.head_object(Bucket=bucket, Key='peer')

            a.stop(); a.start()
            sdk = a.client()
            assert sdk.get_bucket_default_storage_class(Bucket=bucket)['DefaultStorageClassConfiguration']['DefaultStorageClass'] == 'INTELLIGENT_TIERING'
            assert classes(sdk, bucket) == {**expected, 'reader': 'INTELLIGENT_TIERING'}

            for version in sdk.list_object_versions(Bucket=bucket).get('Versions', []):
                sdk.delete_object(Bucket=bucket, Key=version['Key'], VersionId=version['VersionId'])
            for marker in sdk.list_object_versions(Bucket=bucket).get('DeleteMarkers', []):
                sdk.delete_object(Bucket=bucket, Key=marker['Key'], VersionId=marker['VersionId'])
            sdk.delete_bucket(Bucket=bucket)
            sdk.create_bucket(Bucket=bucket)
            assert sdk.get_bucket_default_storage_class(Bucket=bucket)['DefaultStorageClassConfiguration']['DefaultStorageClass'] == 'STANDARD'
            evidence['result'] = 'passed'
        finally:
            a.stop(); b.stop()
    print(json.dumps(evidence))


if __name__ == '__main__':
    sys.exit(run())
