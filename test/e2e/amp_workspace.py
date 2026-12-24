"""Drive Amazon Managed Service for Prometheus through the real binary.

boto3 manages a workspace, a rules namespace and an alert manager definition;
SigV4-signed requests (the Prometheus-compatible APIs are not in boto3) write
samples with remote write, run instant and range queries and read rules, alerts
and recorded series,
across a restart. No AWS account, credentials or network.
"""
import base64
import json
import struct
import sys
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request

from botocore.auth import SigV4Auth
from botocore.awsrequest import AWSRequest
from botocore.credentials import Credentials

from aws_catalog import Team, refused

RULES = """groups:
  - name: availability
    interval: 30s
    rules:
      - alert: TargetDown
        expr: up == 0
        labels:
          severity: page
      - record: job:up:sum
        expr: sum by (job) (up)
"""

ALERT_MANAGER = """alertmanager_config: |
  route:
    receiver: default
  receivers:
    - name: default
      sns_configs:
        - topic_arn: arn:aws:sns:us-east-1:000000000000:alerts
"""


def varint(n):
    out = bytearray()
    while True:
        byte = n & 0x7F
        n >>= 7
        if n:
            out.append(byte | 0x80)
        else:
            out.append(byte)
            return bytes(out)


def field(num, data):
    return varint(num << 3 | 2) + varint(len(data)) + data


def write_request(series):
    body = b''
    for labels, samples in series:
        ts = b''.join(field(1, field(1, k.encode()) + field(2, v.encode())) for k, v in labels)
        for value, millis in samples:
            ts += field(2, varint(1 << 3 | 1) + struct.pack('<d', value) + varint(2 << 3) + varint(millis))
        body += field(1, ts)
    return body


def snappy_literal(data):
    """A snappy block made of literals, which every decoder accepts."""
    out = varint(len(data))
    for start in range(0, len(data), 65536):
        chunk = data[start:start + 65536]
        n = len(chunk) - 1
        out += bytes([n << 2]) if n < 60 else bytes([61 << 2, n & 0xFF, n >> 8]) if n > 255 else bytes([60 << 2, n])
        out += chunk
    return out


def signed(team, method, path, body=b'', headers=None, region='us-east-1'):
    url = team.endpoint + path
    request = AWSRequest(method=method, url=url, data=body, headers=dict(headers or {}))
    SigV4Auth(Credentials('TCSIMCATALOG', 'dummy-local-only'), 'aps', region).add_auth(request)
    prepared = urllib.request.Request(url, data=body or None, method=method, headers={**dict(request.headers.items()), 'X-Simulator-Token': team.token})
    try:
        with urllib.request.urlopen(prepared, timeout=10) as response:
            text = response.read()
            return response.status, json.loads(text) if text else None
    except urllib.error.HTTPError as error:
        text = error.read()
        return error.code, json.loads(text) if text else None


def remote_write(team, workspace, series):
    return signed(team, 'POST', f'/workspaces/{workspace}/api/v1/remote_write', snappy_literal(write_request(series)),
                  {'Content-Encoding': 'snappy', 'Content-Type': 'application/x-protobuf', 'X-Prometheus-Remote-Write-Version': '0.1.0'})


def query(team, workspace, text):
    return signed(team, 'GET', f'/workspaces/{workspace}/api/v1/query?' + urllib.parse.urlencode({'query': text}))


def query_range(team, workspace, text, start, end, step):
    return signed(team, 'GET', f'/workspaces/{workspace}/api/v1/query_range?' + urllib.parse.urlencode({'query': text, 'start': start, 'end': end, 'step': step}))


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            amp = team.client('amp')
            workspace = amp.create_workspace(alias='e2e')['workspaceId']
            amp.create_rule_groups_namespace(workspaceId=workspace, name='ops', data=RULES.encode())
            amp.create_alert_manager_definition(workspaceId=workspace, data=ALERT_MANAGER.encode())
            refused('ConflictException', lambda: amp.create_alert_manager_definition(workspaceId=workspace, data=ALERT_MANAGER.encode()), 409)
            refused('ValidationException', lambda: amp.put_alert_manager_definition(workspaceId=workspace,
                    data=ALERT_MANAGER.replace('sns_configs', 'slack_configs').encode()), 400)
            described = amp.describe_alert_manager_definition(workspaceId=workspace)['alertManagerDefinition']
            assert described['status']['statusCode'] == 'ACTIVE' and described['data'] == ALERT_MANAGER.encode(), described
            refused('ValidationException', lambda: amp.create_rule_groups_namespace(workspaceId=workspace, name='bad',
                    data=b'groups:\n  - name: g\n    interval: 10s\n'), 400)
            now = int(time.time() * 1000)
            status, _ = remote_write(team, workspace, [
                ([('__name__', 'up'), ('job', 'api'), ('instance', 'a')], [(1.0, now)]),
                ([('__name__', 'up'), ('job', 'api'), ('instance', 'b')], [(0.0, now)]),
            ])
            assert status == 200, status
            status, body = remote_write(team, workspace, [([('job', 'nameless')], [(1.0, now)])])
            assert status == 400 and body['errorType'] == 'bad_data', body
            status, body = query(team, workspace, 'sum by (job) (up)')
            assert status == 200 and body['data']['result'][0]['metric'] == {'job': 'api'} and body['data']['result'][0]['value'][1] == '1', body
            status, body = query(team, workspace, 'rate(up[5m])')
            assert status == 400 and 'functions' in body['error'], body
            status, body = query_range(team, workspace, 'sum(up)', now // 1000, now // 1000 + 2, '1s')
            assert status == 200 and body['data']['resultType'] == 'matrix', body
            assert body['data']['result'][0]['values'][-1] == [now // 1000 + 2, '1'], body
            status, body = query_range(team, workspace, 'up', 0, 11001, '1')
            assert status == 400 and '11,000 points' in body['error'], body
            status, _ = signed(team, 'GET', f'/workspaces/{workspace}/api/v1/labels')
            assert status == 501, status

            # The rule is evaluated every 30 s from its first slot after upload.
            deadline = time.monotonic() + 75
            while True:
                status, body = signed(team, 'GET', f'/workspaces/{workspace}/api/v1/alerts')
                assert status == 200, body
                alerts = body['data']['alerts']
                if alerts:
                    break
                assert time.monotonic() < deadline, 'no alert became active'
                time.sleep(2)
            [alert] = alerts
            assert alert['state'] == 'firing' and alert['labels'] == {'alertname': 'TargetDown', 'instance': 'b', 'job': 'api', 'severity': 'page'}, alert

            team.stop()
            team.start()
            amp = team.client('amp')
            status, body = query(team, workspace, 'count(up)')
            assert status == 200 and body['data']['result'][0]['value'][1] == '2', body
            # The recording rule ran at the same evaluation, before the restart.
            slot = now // 30000 * 30 + 30
            status, body = query_range(team, workspace, 'job:up:sum', slot, slot, 30)
            assert status == 200 and body['data']['result'] == [{'metric': {'__name__': 'job:up:sum', 'job': 'api'}, 'values': [[slot, '1']]}], body
            status, body = signed(team, 'GET', f'/workspaces/{workspace}/api/v1/rules')
            rules = body['data']['groups'][0]['rules']
            assert [r['type'] for r in rules] == ['alerting', 'recording'] and all(r['health'] == 'ok' for r in rules), rules
            assert amp.describe_alert_manager_definition(workspaceId=workspace)['alertManagerDefinition']['data'] == ALERT_MANAGER.encode()

            # Region isolation.
            status, body = signed(team, 'GET', f'/workspaces/{workspace}/api/v1/alerts', region='ap-northeast-1')
            assert status == 404, (status, body)

            amp.delete_alert_manager_definition(workspaceId=workspace)
            refused('ResourceNotFoundException', lambda: amp.describe_alert_manager_definition(workspaceId=workspace), 404)
            amp.delete_rule_groups_namespace(workspaceId=workspace, name='ops')
            amp.delete_workspace(workspaceId=workspace)
            status, _ = query(team, workspace, 'up')
            assert status == 404, status
            assert amp.list_workspaces()['workspaces'] == []
        finally:
            if team.process:
                team.stop()
    print('amp workspace lifecycle: ok')


if __name__ == '__main__':
    sys.exit(main())
