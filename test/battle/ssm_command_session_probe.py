"""Opt-in SSM acceptance on the existing paired local rehearsal, using two fixed sleep durations."""
from collections import Counter
from contextlib import closing, contextmanager
from datetime import datetime, timezone
from http.client import HTTPConnection
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import sqlite3
import time
from urllib.parse import urlsplit
from uuid import UUID

from botocore.auth import SigV4Auth
from botocore.awsrequest import AWSRequest
from botocore.credentials import Credentials
from botocore.exceptions import ClientError


DOCUMENT = 'AWS-RunShellScript'
UNKNOWN = 'Command outcome is unknown. Reconcile with ListCommands/GetCommandInvocation; do not resubmit.'


def _origin(endpoint):
    parsed = urlsplit(endpoint)
    assert parsed.hostname == '127.0.0.1' and parsed.port and endpoint == f'http://127.0.0.1:{parsed.port}'
    return parsed


def _scope(team, endpoint, region, instance_id, peer_endpoint, peer_instance_id, coordination_dir, work_dir):
    assert team in ('a', 'b') and _origin(endpoint).port != _origin(peer_endpoint).port
    assert region in ('us-east-1', 'us-west-2', 'eu-west-1', 'ap-northeast-1')
    assert re.fullmatch(r'i-[a-f0-9]{17}', instance_id) and re.fullmatch(r'i-[a-f0-9]{17}', peer_instance_id)
    assert instance_id != peer_instance_id
    work = Path(work_dir).resolve(strict=True)
    coord = Path(coordination_dir).resolve(strict=True)
    assert work == coord.parent / ('team-' + team) and coord.name == 'coordination'
    ready = json.loads((coord / (team + '-ready.json')).read_text())
    assert ready == {'instanceId': instance_id, 'region': region, 'endpoint': endpoint}
    return work


def _credentials(client, arn, external_id, session):
    issued = client('sts').assume_role(RoleArn=arn, RoleSessionName=session, ExternalId=external_id,
                                     DurationSeconds=3600)['Credentials']
    return {'aws_access_key_id': issued['AccessKeyId'], 'aws_secret_access_key': issued['SecretAccessKey'],
            'aws_session_token': issued['SessionToken']}


@contextmanager
def _commands(client, command_role, endpoint, region, instance_id):
    external = secrets.token_urlsafe(32)
    trust = {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': 'sts:AssumeRole',
             'Principal': {'AWS': 'arn:aws:iam::999999999999:root'},
             'Condition': {'StringEquals': {'sts:ExternalId': external}}}]}
    policy = {'Version': '2012-10-17', 'Statement': [
        {'Effect': 'Allow', 'Action': 'ssm:SendCommand', 'Resource': [f'arn:aws:ssm:{region}::document/{DOCUMENT}',
          f'arn:aws:ec2:{region}:000000000000:instance/{instance_id}']},
        {'Effect': 'Allow', 'Action': ['ssm:GetCommandInvocation', 'ssm:ListCommands'], 'Resource': '*'}]}
    with command_role(client('iam'), trust, policy) as arn:
        with closing(client('ssm', _credentials(client, arn, external, 'command-observer'))) as ssm:
            assert ssm.meta.endpoint_url == endpoint and ssm.meta.region_name == region
            counts = Counter()

            def observe(request, **_):
                assert request.method == 'POST' and request.url == endpoint + '/'
                hdr = {k.lower(): v.decode() if isinstance(v, bytes) else v for k, v in request.headers.items()}
                assert hdr['authorization'].startswith('AWS4-HMAC-SHA256 ') and f'/{region}/ssm/aws4_request' in hdr['authorization']
                assert hdr.get('x-amz-security-token') and not any(k.startswith('x-simulator-') for k in hdr)
                op = hdr['x-amz-target'].removeprefix('AmazonSSM.')
                assert op in ('SendCommand', 'GetCommandInvocation', 'ListCommands')
                counts[op] += 1
                if op == 'SendCommand':
                    assert counts[op] == 1, 'unexpected second SendCommand attempt'

            ssm.meta.events.register('before-send.ssm', observe)
            yield ssm, counts


def _submit(ssm, instance_id, *, cutoff):
    # Neither sleep touches guest files, reads data, or accepts user input.
    request = {'DocumentName': DOCUMENT, 'InstanceIds': [instance_id],
               'Parameters': {'commands': ['sleep 45' if cutoff else 'sleep 8']},
               'TimeoutSeconds': 30 if cutoff else 60, 'Comment': 'ssm-observer-' + secrets.token_hex(8)}
    result = ssm.send_command(**request)
    assert result['ResponseMetadata']['HTTPStatusCode'] == 200
    saved = result['Command']
    assert all(saved.get(key) == value for key, value in request.items())
    identifier = saved['CommandId']
    parsed = UUID(identifier)
    assert parsed.version == 4 and str(parsed) == identifier and isinstance(saved['RequestedDateTime'], datetime)
    return saved


def _list_one(ssm, saved):
    after = datetime.fromtimestamp(int(saved['RequestedDateTime'].timestamp()) - 1, timezone.utc)
    reply = ssm.list_commands(Filters=[{'key': 'InvokedAfter', 'value': after.strftime('%Y-%m-%dT%H:%M:%SZ')}], MaxResults=50)
    assert reply['ResponseMetadata']['HTTPStatusCode'] == 200 and not reply.get('NextToken')
    assert reply['Commands'] == [saved], 'fresh scoped role should have exactly the original command'


def _invocation(ssm, saved):
    try:
        reply = ssm.get_command_invocation(CommandId=saved['CommandId'], InstanceId=saved['InstanceIds'][0])
    except ClientError as error:
        if (error.response['ResponseMetadata']['HTTPStatusCode'] == 500 and
                error.response['Error'] == {'Code': 'InternalServerError', 'Message': UNKNOWN}):
            return None
        raise
    assert reply['ResponseMetadata']['HTTPStatusCode'] == 200
    assert reply['CommandId'] == saved['CommandId'] and reply['InstanceId'] == saved['InstanceIds'][0]
    assert reply['DocumentName'] == DOCUMENT and reply['Comment'] == saved['Comment']
    return reply


class ObserverDeadline(TimeoutError):
    """Our local observation ended while the last signed read was InProgress."""


def _running(reply):
    assert reply['Status'] == reply['StatusDetails'] == 'InProgress' and reply['ResponseCode'] == -1
    assert reply.get('ExecutionStartDateTime') and not reply.get('ExecutionEndDateTime')


def _wait_for_start(ssm, saved):
    deadline = time.monotonic() + 15
    while time.monotonic() < deadline:
        reply = _invocation(ssm, saved)
        if reply is not None:
            _running(reply)
            return
        time.sleep(.25)
    raise TimeoutError('did not observe the physical command in progress')


def _wait_for_outcome(ssm, saved, deadline, *, cutoff):
    while True:
        reply = _invocation(ssm, saved)
        if reply is None:
            assert cutoff and time.time() >= saved['RequestedDateTime'].timestamp() + saved['TimeoutSeconds']
            return 'Unknown'
        if reply['Status'] != 'InProgress':
            assert not cutoff and reply['Status'] == reply['StatusDetails'] == 'Success'
            assert reply['ResponseCode'] == 0 and reply.get('ExecutionStartDateTime') and reply.get('ExecutionEndDateTime')
            assert reply['StandardOutputContent'] == reply['StandardErrorContent'] == ''
            return 'Success'
        _running(reply)
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise ObserverDeadline('last signed read was still InProgress')
        time.sleep(min(.25, remaining))


def _stored(work, saved, expected):
    # Read only the addressed row and its canonical backend receipt. Never export the raw record or token.
    path = work / 'state.db'
    assert path.is_file() and not path.is_symlink()
    with closing(sqlite3.connect(path.as_uri() + '?mode=ro', uri=True, timeout=5)) as db:
        rows = db.execute('''SELECT json_extract(c.record,'$.Targets[0].Observation.State'),
                      json_extract(o.observation,'$.State'), json_extract(o.observation,'$.CleanupRequired'),
                      json_extract(o.observation,'$.StartedAt'), json_extract(o.observation,'$.Intent.Command'),
                      json_extract(c.record,'$.Request.InstanceIds[0]'), json_extract(c.record,'$.Request.TimeoutSeconds'),
                      json_extract(c.record,'$.RequestedAt'), json_extract(c.record,'$.Targets[0].Observation.CleanupRequired'),
                      json_extract(c.record,'$.Request.Parameters.commands[0]')
                  FROM aws_ssm_commands c JOIN aws_ssm_command_tokens t ON t.command_id=c.id
                  JOIN aws_canonical_commands o ON o.token=t.token WHERE c.id=?''', (saved['CommandId'],)).fetchall()
    assert len(rows) == 1
    stored, observed, debt, started, command, instance, timeout, requested, stored_debt, script = rows[0]
    assert expected == stored == observed and debt == stored_debt == int(expected == 'Unknown')
    assert requested == round(saved['RequestedDateTime'].timestamp() * 1000) and started >= requested
    assert command == saved['CommandId'] and instance == saved['InstanceIds'][0] and timeout == saved['TimeoutSeconds']
    assert script == saved['Parameters']['commands'][0]


def _saved_frame(work, identifier):
    path = work / 'state.db'
    assert path.is_file() and not path.is_symlink() and str(UUID(identifier)) == identifier
    with closing(sqlite3.connect(path.as_uri() + '?mode=ro', uri=True, timeout=5)) as db:
        rows = db.execute('''SELECT c.record, o.intent, o.observation FROM aws_ssm_commands c
                          JOIN aws_ssm_command_tokens t ON t.command_id=c.id
                          JOIN aws_canonical_commands o ON o.token=t.token WHERE c.id=?''', (identifier,)).fetchall()
    assert len(rows) == 1
    record, _, observation = rows[0]
    stored, observed = json.loads(record), json.loads(observation)
    assert stored['CommandId'] == observed['Intent']['Command'] == identifier
    assert stored['Targets'][0]['Observation'] == observed and observed['State'] == 'Success' and observed['ExitCode'] == 0
    return hashlib.sha256(json.dumps(rows[0], separators=(',', ':')).encode()).hexdigest()


def _terminal_response_observer(endpoint):
    # Observe the page's own fetch response while it still owns the body. The
    # original request arguments and Response are never changed or replayed.
    return r"""((endpoint) => {
      const nativeFetch = window.fetch;
      const observations = {StartSession: [], TerminateSession: []};
      Object.defineProperty(window, '__ssmAcceptanceResponses', {value: observations});
      window.fetch = function(...args) {
        const input = args[0], init = args[1] || {};
        const url = new URL(input instanceof Request ? input.url : input, location.href);
        const headers = new Headers(init.headers || (input instanceof Request ? input.headers : undefined));
        const method = init.method || (input instanceof Request ? input.method : 'GET');
        const target = headers.get('x-amz-target');
        const operation = target === 'AmazonSSM.StartSession' ? 'StartSession' :
          target === 'AmazonSSM.TerminateSession' ? 'TerminateSession' : null;
        if (method !== 'POST' || url.href !== endpoint + '/_simulator/v1/terminal-control' || !operation)
          return nativeFetch.apply(this, args);
        let finish;
        const capture = {method, target, url: url.href, body: new Promise(resolve => {finish = resolve;})};
        observations[operation].push(capture);
        return nativeFetch.apply(this, args).then(response => {
          capture.status = response.status;
          capture.redirected = response.redirected;
          try {
            response.clone().json().then(value => {
              if (!value || typeof value !== 'object' || Array.isArray(value) || typeof value.SessionId !== 'string') {
                finish({available: false, errorType: 'InvalidResponseShape'});
                return;
              }
              if (operation === 'TerminateSession' && (!value || typeof value !== 'object' ||
                  Array.isArray(value) || Object.keys(value).length !== 1 || !Object.hasOwn(value, 'SessionId'))) {
                finish({available: false, errorType: 'InvalidResponseShape'});
                return;
              }
              finish({available: true, value: {SessionId: value.SessionId}});
            }, error => finish({available: false, errorType: error instanceof Error ? error.name : 'UnknownError'}));
          } catch (error) {
            finish({available: false, errorType: error instanceof Error ? error.name : 'UnknownError'});
          }
          return response;
        }, error => {
          finish({available: false, errorType: error instanceof Error ? error.name : 'UnknownError'});
          throw error;
        });
      };
    })(""" + json.dumps(endpoint) + ')'


def _observed_terminal_body(page, endpoint, operation):
    observed = page.evaluate("""async operation => {
      const entries = window.__ssmAcceptanceResponses?.[operation];
      if (!entries || entries.length !== 1 || !entries[0].body)
        return {available: false, errorType: 'MissingOrRepeatedObservation'};
      const capture = entries[0];
      const body = await capture.body;
      return {method: capture.method, target: capture.target, url: capture.url,
        status: capture.status, redirected: capture.redirected, body};
    }""", operation)
    assert observed.get('url') == endpoint + '/_simulator/v1/terminal-control'
    assert observed.get('method') == 'POST' and observed.get('target') == 'AmazonSSM.' + operation
    assert observed.get('status') == 200 and observed.get('redirected') is False
    assert observed['body'].get('available') is True, 'actual browser response clone unavailable'
    return observed['body']['value']


def _session(endpoint, region, instance_id, viewer):
    from playwright.sync_api import expect, sync_playwright

    origin = _origin(endpoint)
    payload = json.dumps({'InstanceId': instance_id, 'Region': region}).encode()
    path = '/_simulator/v1/console-handoffs'
    signed = AWSRequest(method='POST', url=endpoint + path, data=payload, headers={'Content-Type': 'application/json'})
    SigV4Auth(Credentials(viewer['aws_access_key_id'], viewer['aws_secret_access_key'], viewer['aws_session_token']),
              'sts', region).add_auth(signed)
    with closing(HTTPConnection(origin.hostname, origin.port, timeout=15)) as conn:
        conn.request('POST', path, payload, dict(signed.headers))
        response = conn.getresponse()
        assert response.status == 200
        code = json.load(response)['Code']
        assert re.fullmatch('[0-9a-f]{64}', code)
    with sync_playwright() as p:
        executable = os.environ.get('CHROMIUM_EXECUTABLE') or shutil.which('chromium')
        with p.chromium.launch(executable_path=executable, chromium_sandbox=True) as browser:
            with browser.new_context(locale='en-US', service_workers='block') as context:
                login = context.request.post(endpoint + '/_simulator/login', headers={'Origin': endpoint},
                                             form={'handoff': code}, max_redirects=0)
                destination = '/_simulator/console/#/home?region=' + region
                assert login.status == 303 and login.headers['location'] == destination
                login.dispose()
                context.add_init_script(_terminal_response_observer(endpoint))
                page = context.new_page()
                outside = []

                def guard(route):
                    url = urlsplit(route.request.url)
                    if (url.scheme, url.netloc) == (origin.scheme, origin.netloc):
                        route.continue_()
                    else:
                        outside.append(True)
                        route.abort()

                page.route('**/*', guard)
                errors = []
                page.on('pageerror', lambda _: errors.append(True))
                page.goto(endpoint + '/_simulator/console/#/session-manager?region=' + region)
                row = page.get_by_role('row').filter(has_text=instance_id)
                expect(row).to_contain_text(region)
                page.reload()
                expect(row).to_contain_text(region)
                page.goto(endpoint + destination)
                expect(page.get_by_role('heading', name='Console Home', exact=True)).to_be_visible()
                page.get_by_role('button', name='Services', exact=True).click()
                page.get_by_role('menuitem', name='Session Manager', exact=True).click()
                expect(row).to_contain_text(region)
                expect(row).to_contain_text('Connectable', timeout=120000)

                def action(operation, button):
                    with page.expect_response(lambda r: r.url == endpoint + '/_simulator/v1/terminal-control' and
                            r.request.headers.get('x-amz-target') == 'AmazonSSM.' + operation) as emitted:
                        page.get_by_role('button', name=button, exact=True).click()
                    res = emitted.value
                    headers = res.request.all_headers()
                    assert res.status == 200 and res.request.method == 'POST' and res.request.redirected_from is None
                    assert headers.get('cookie') and 'authorization' not in headers and 'x-simulator-token' not in headers
                    return res.request.post_data_json, _observed_terminal_body(page, endpoint, operation)

                body, start = action('StartSession', 'Start session')
                assert body == {'Target': instance_id, 'DocumentName': 'SSM-SessionManagerRunShell'}
                sid = start['SessionId']
                assert isinstance(sid, str) and re.fullmatch(r'[A-Za-z0-9_:.@+=,\-]{1,256}', sid)
                attempted_termination = False
                try:
                    expect(page.get_by_role('heading', name=instance_id + ' · open', exact=True)).to_be_visible(timeout=30000)
                    # No input frames are sent to the terminal.
                    attempted_termination = True
                    body, ended = action('TerminateSession', 'Terminate')
                    assert body == ended == {'SessionId': sid}
                    expect(page.get_by_role('heading', name=instance_id + ' · terminated', exact=True)).to_be_visible()
                    assert page.evaluate("Object.fromEntries(Object.entries(window.__ssmAcceptanceResponses).map(([key, values]) => [key, values.length]))") == {'StartSession': 1, 'TerminateSession': 1}
                finally:
                    if not attempted_termination:
                        # An interrupted UI assertion must release the one known session.
                        # An attempted but unacknowledged Terminate is left to deployment teardown.
                        cleanup = context.request.post(endpoint + '/_simulator/v1/terminal-control',
                            data={'SessionId': sid}, headers={'Origin': endpoint, 'Content-Type': 'application/x-amz-json-1.1',
                                                           'X-Amz-Target': 'AmazonSSM.TerminateSession'}, max_redirects=0)
                        try:
                            if cleanup.status != 200 or cleanup.json() != {'SessionId': sid}:
                                raise RuntimeError('known participant session cleanup unconfirmed')
                        finally:
                            cleanup.dispose()
                assert not outside and not errors
    return {'startHTTP': 200, 'terminateHTTP': 200, 'sameSessionId': True, 'channelOpen': True,
            'inputSent': False, 'directRoute': True, 'reload': True, 'servicesMenu': True}


def run(*, client, endpoint, region, instance_id, viewer_role_arn, external_id, peer_instance_id, peer_endpoint,
        coordination_dir, team, work_dir, command_role):
    from ssm_inventory_probe import Pair

    work = _scope(team, endpoint, region, instance_id, peer_endpoint, peer_instance_id, coordination_dir, work_dir)
    pair = Pair(coordination_dir, team)
    with _commands(client, command_role, endpoint, region, instance_id) as (ssm, counts):
        saved = _submit(ssm, instance_id, cutoff=False)
        _wait_for_start(ssm, saved)
        until = time.monotonic() + 1
        try:
            _wait_for_outcome(ssm, saved, until, cutoff=False)
        except ObserverDeadline:
            assert time.monotonic() >= until
        else:
            raise AssertionError('the first observer did not time out on an active command')
        assert _wait_for_outcome(ssm, saved, time.monotonic() + 60, cutoff=False) == 'Success'
        _stored(work, saved, 'Success')
        _list_one(ssm, saved)
        pair.publish('short-command', commandId=saved['CommandId'])
        peer = pair.wait('short-command')['commandId']
        assert str(UUID(peer)) == peer and peer != saved['CommandId']
        try:
            ssm.get_command_invocation(CommandId=peer, InstanceId=instance_id)
        except ClientError as error:
            assert error.response['ResponseMetadata']['HTTPStatusCode'] == 400
            assert error.response['Error']['Code'] == 'InvalidCommandId'
        else:
            raise AssertionError('peer command unexpectedly visible from own process')
        assert _invocation(ssm, saved)['Status'] == 'Success'
        assert counts['SendCommand'] == 1
    report = {'passed': True, 'shortCommand': 'Success', 'observerDeadlineWhileRunning': True,
              'signedCalls': dict(counts), 'peerCommandAbsent': True, 'storedObservation': True}
    if team == 'b':
        report['storedFrameSHA256'] = _saved_frame(work, saved['CommandId'])
    if team == 'a':
        viewer = _credentials(client, viewer_role_arn, external_id, 'session-observer')
        report['browser'] = _session(endpoint, region, instance_id, viewer)
    with (work / 'command-session.json').open('x') as output:
        json.dump(report, output, sort_keys=True)
    return report


def timeout_before_teardown(*, client, endpoint, region, instance_id, peer_instance_id, peer_endpoint,
                            coordination_dir, team, work_dir, command_role, viewer_role_arn, external_id):
    assert team == 'a'
    work = _scope(team, endpoint, region, instance_id, peer_endpoint, peer_instance_id, coordination_dir, work_dir)
    coord = Path(coordination_dir)
    assert all((coord / (t + '-finished.json')).is_file() for t in ('a', 'b'))
    with _commands(client, command_role, endpoint, region, instance_id) as (ssm, counts):
        saved = _submit(ssm, instance_id, cutoff=True)
        _wait_for_start(ssm, saved)
        assert _wait_for_outcome(ssm, saved, time.monotonic() + 45, cutoff=True) == 'Unknown'
        _list_one(ssm, saved)
        _stored(work, saved, 'Unknown')
        assert _invocation(ssm, saved) is None and counts['SendCommand'] == 1
    report = {'passed': True, 'timeoutSeconds': 30, 'observedBeforeCutoff': 'InProgress', 'nativeAfterCutoff': 'Unknown',
              'httpStatus': 500, 'cleanupRequired': True, 'storedObservation': True, 'signedCalls': dict(counts)}
    with (work / 'command-cutoff.json').open('x') as output:
        json.dump(report, output, sort_keys=True)
    return report


def verify_peer_after_exit(*, work_dir, coordination_dir):
    work, coord = Path(work_dir).resolve(strict=True), Path(coordination_dir).resolve(strict=True)
    assert work == coord.parent / 'team-b' and coord.name == 'coordination'
    assert json.loads((coord / 'a-exited.json').read_text()) == {'cleanPhysicalExit': True}
    earlier = json.loads((work / 'command-session.json').read_text())
    identifier = json.loads((coord / 'b-short-command.json').read_text())['commandId']
    assert earlier['passed'] and _saved_frame(work, identifier) == earlier['storedFrameSHA256']
    return {'passed': True, 'commandFramePreservedAfterPeerExit': True}
