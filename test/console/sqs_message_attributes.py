"""Opt-in shipped SQS console + pinned SDK message-attribute regression.

Uses authenticated numeric loopback and JSDOM, not Chromium. Build the current
binary, then run with the repository test requirements and JSDOM_MODULE set.
"""
from contextlib import closing, contextmanager
import hashlib
import http.client
import json
import os
from pathlib import Path
import re
import shutil
import signal
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlencode, urlsplit

ROOT = Path(__file__).resolve().parents[2]
os.environ.update(AWS_CONFIG_FILE='/dev/null', AWS_SHARED_CREDENTIALS_FILE='/dev/null',
                  AWS_EC2_METADATA_DISABLED='true')
import boto3
from botocore.config import Config
from botocore import __version__ as botocore_version


@contextmanager
def running():
    binary = Path(os.environ.get('SIMULATOR_BINARY', ROOT / 'dist/tenkacloud-simulator')).resolve(strict=True)
    with tempfile.TemporaryDirectory(prefix='sqs-attributes-') as name:
        directory = Path(name)
        standalone = directory / 'simulator'
        shutil.copyfile(binary, standalone)
        standalone.chmod(0o700)
        with (directory / 'startup.log').open('w+b') as log:
            proc = subprocess.Popen([standalone, '--listen', '127.0.0.1:0', '--state', 'state.db',
                                     '--token-file', 'operator-token'], cwd=directory,
                                    env={'PATH': '/nonexistent'}, stdout=log, stderr=log)
            try:
                for _ in range(250):
                    assert proc.poll() is None, 'Simulator exited during startup'
                    match = re.search(r'^AWS simulation endpoint (http://127\.0\.0\.1:[1-9][0-9]*)$',
                                      (directory / 'startup.log').read_text(), flags=re.M)
                    if match:
                        yield match[1], (directory / 'operator-token').read_text().strip()
                        break
                    time.sleep(.05)
                else:
                    raise AssertionError('Simulator did not become ready')
            finally:
                if proc.poll() is None:
                    proc.send_signal(signal.SIGTERM)
                    try:
                        proc.wait(timeout=10)
                    except subprocess.TimeoutExpired:
                        proc.kill()
                        proc.wait()
                        raise
                assert proc.returncode == 0, f'Simulator exit {proc.returncode}'


def sdk(endpoint, token):
    origin = urlsplit(endpoint)
    assert origin.scheme == 'http' and origin.hostname == '127.0.0.1' and origin.port
    client = boto3.client('sqs', endpoint_url=endpoint, region_name='us-east-1',
                          aws_access_key_id='TCSIM_SQS_ATTRIBUTES', aws_secret_access_key='dummy-fixture-only',
                          config=Config(retries={'max_attempts': 0}, proxies={}))

    def local_only(request, **_):
        destination = urlsplit(request.url)
        assert (destination.scheme, destination.netloc) == (origin.scheme, origin.netloc)
        request.headers['X-Simulator-Token'] = token

    client.meta.events.register('before-send.sqs', local_only)
    return client


def run(asset):
    with running() as (endpoint, token), closing(sdk(endpoint, token)) as client:
        name = 'sqs-attributes-fixture'
        queue = client.create_queue(QueueName=name)['QueueUrl']
        expected = [
            ['Amount', 'Number.usd', '12345678901234567890.0123'],
            ['Document', 'Binary.blob', 'AAH/'],
            ['Label', 'String', '受注 <b>example</b>'],
        ]
        populated = client.send_message(QueueUrl=queue, MessageBody='populated body', MessageAttributes={
            'Amount': {'DataType': expected[0][1], 'StringValue': expected[0][2]},
            'Document': {'DataType': expected[1][1], 'BinaryValue': b'\x00\x01\xff'},
            'Label': {'DataType': expected[2][1], 'StringValue': expected[2][2]},
        })['MessageId']
        plain = client.send_message(QueueUrl=queue, MessageBody='plain body')['MessageId']
        with closing(http.client.HTTPConnection('127.0.0.1', urlsplit(endpoint).port, timeout=8)) as conn:
            conn.request('POST', '/_simulator/login', urlencode({'token': token}),
                         {'Content-Type': 'application/x-www-form-urlencoded'})
            response = conn.getresponse()
            assert response.status == 303
            cookie = response.headers['Set-Cookie'].split(';', 1)[0]
            response.read()
        try:
            subprocess.run(['node', str(Path(__file__).with_suffix('.cjs'))], text=True, check=True, timeout=40,
                           input=json.dumps(dict(endpoint=endpoint, cookie=cookie, name=name, expected=expected,
                                                 populated=populated, plain=plain, asset=asset)))
        finally:
            client.delete_queue(QueueUrl=queue)
            assert not client.list_queues().get('QueueUrls')
    print('PASS shipped SQS console: native typed attributes, selected message only, empty/poll reset and private receipts.')


if __name__ == '__main__':
    assert __debug__ and (boto3.__version__, botocore_version) == ('1.42.0', '1.41.6')
    assert not sys.argv[1:]
    run(hashlib.sha256((ROOT / 'internal/server/web/app.js').read_bytes()).hexdigest())
