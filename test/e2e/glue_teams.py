"""Drive the visual Glue job run for two teams through boto3, the console and Scalar Send.

Each team is a separate simulator process with its own SQLite file and token
authority. The script checks: the same bucket, role and job names hold each
team's own data and runs; a token of the other team gets HTTP 401 and a run ID
of the other team is not found; a participant identity is held to its allow,
explicit deny and default deny for glue:StartJobRun, glue:GetJobRun and
glue:GetJobRuns, and a refused start records no run and writes no object; a
StartJobRun whose connection closes before the announced body ends records no
run and writes no object, and the same request sent whole runs once; both
teams keep their runs and output objects across a restart; the console panel
starts a run and lists the runs the SDK lists at 1440x960 and 390x844; a Scalar
Send of GetJobRuns and GetJobRun in the API reference returns the runs the SDK
returns; deleting one team's job deletes its runs and leaves the other team's
in place.

Run by hand against dist/tenkacloud-simulator (CI does not run this script):
  SIMULATOR_BINARY=dist/tenkacloud-simulator python -B test/e2e/glue_teams.py
Needs boto3, playwright and a Chromium binary (CHROMIUM_EXECUTABLE;
CHROMIUM_NO_SANDBOX=1 when running as root).
"""
import json
import os
import re
import socket
import tempfile
import urllib.error
import urllib.request
from contextlib import ExitStack
from pathlib import Path
from urllib.parse import urlsplit

from botocore.exceptions import ClientError
from playwright.sync_api import expect, sync_playwright

from aws_catalog import Team
from glue_job_run import JOB, POLICY, S3, TRUST

TARGET = 'AWSGlue.'
JOB_ARN = 'arn:aws:glue:us-east-1:000000000000:job/'
CSV = {
    'a': 'id,name,qty,note\n1,apple,3,"red, sweet"\n2,pear,5,green\n',
    'b': 'id,name,qty,note\n7,plum,1,dark\n',
}
OUTPUT = {
    'a': 'fruit_id,label\n1,apple\n2,pear\n',
    'b': 'fruit_id,label\n7,plum\n',
}


def refused(call, code, status):
    try:
        call()
    except ClientError as error:
        meta = error.response
        assert meta['Error']['Code'] == code and meta['ResponseMetadata']['HTTPStatusCode'] == status, meta
        return meta
    raise AssertionError('expected ' + code)


def prepare(team, key):
    """A bucket with this team's CSV, the role the job runs with, and the visual job."""
    s3, iam, glue = team.client('s3', config=S3), team.client('iam'), team.client('glue')
    s3.create_bucket(Bucket='lake')
    s3.put_object(Bucket='lake', Key='raw/fruit.csv', Body=CSV[key].encode())
    iam.create_role(RoleName='glue-job', AssumeRolePolicyDocument=TRUST)
    iam.put_role_policy(RoleName='glue-job', PolicyName='lake', PolicyDocument=POLICY)
    glue.create_job(**JOB)


def state(team):
    """Run IDs and states of the job, newest first, and the output keys in the bucket."""
    glue, s3 = team.client('glue'), team.client('s3', config=S3)
    runs = [(r['Id'], r['JobRunState']) for r in glue.get_job_runs(JobName=JOB['Name'])['JobRuns']]
    keys = [o['Key'] for o in s3.list_objects_v2(Bucket='lake', Prefix='curated/').get('Contents', [])]
    return runs, keys


def output(team, run_id):
    s3 = team.client('s3', config=S3)
    return s3.get_object(Bucket='lake', Key=f'curated/fruit/run-{run_id}-part-r-00000')['Body'].read().decode()


def dropped_start(team, *, wait_for_timeout=False):
    """Send a StartJobRun whose body never completes, then close the socket."""
    body = json.dumps({'JobName': JOB['Name']}).encode()
    head = (f'POST / HTTP/1.1\r\nHost: 127.0.0.1:{team.port}\r\nX-Simulator-Token: {team.token}\r\n'
            f'X-Amz-Target: {TARGET}StartJobRun\r\nContent-Type: application/x-amz-json-1.1\r\n'
            'Authorization: AWS4-HMAC-SHA256 Credential=TCSIMCATALOG/20261213/us-east-1/glue/aws4_request, SignedHeaders=host, Signature=0\r\n'
            f'Content-Length: {len(body)}\r\nConnection: close\r\n\r\n').encode()
    with socket.create_connection(('127.0.0.1', team.port), timeout=5) as connection:
        connection.sendall(head + body[: len(body) // 2])
        if wait_for_timeout:
            # The server is waiting for the second half. A client deadline must
            # expire without producing a response or committing a partial run.
            connection.settimeout(0.3)
            try:
                connection.recv(1)
            except TimeoutError:
                pass
            else:
                raise AssertionError('server replied to an incomplete StartJobRun')
            finally:
                connection.settimeout(5)
        connection.shutdown(socket.SHUT_WR)
        reply = b''
        while chunk := connection.recv(65536):
            reply += chunk
    return reply.split(b'\r\n', 1)[0], head, body


def whole_start(team, head, body):
    """The same raw request as dropped_start, sent whole."""
    with socket.create_connection(('127.0.0.1', team.port), timeout=5) as connection:
        connection.sendall(head + body)
        reply = b''
        while chunk := connection.recv(65536):
            reply += chunk
    status, _, rest = reply.partition(b'\r\n')
    return status, json.loads(rest.split(b'\r\n\r\n', 1)[1])


def participant(team):
    """A participant may read runs of the job but is explicitly denied starting it."""
    team.control('PUT', '/_simulator/v1/iam/principals/analyst/policy', {'Version': '2012-10-17', 'Statement': [
        {'Effect': 'Allow', 'Action': ['glue:GetJobRun', 'glue:GetJobRuns', 'glue:StartJobRun'], 'Resource': JOB_ARN + JOB['Name']},
        {'Effect': 'Deny', 'Action': 'glue:StartJobRun', 'Resource': JOB_ARN + JOB['Name']}]})
    token = team.control('POST', '/_simulator/v1/access', {'Principal': 'analyst'})['AccessToken']
    analyst = team.client('glue', token=token)
    before = state(team)
    runs = analyst.get_job_runs(JobName=JOB['Name'])['JobRuns']
    assert [(r['Id'], r['JobRunState']) for r in runs] == before[0], (runs, before)
    assert analyst.get_job_run(JobName=JOB['Name'], RunId=before[0][0][0])['JobRun']['JobRunState'] == 'SUCCEEDED'
    refused(lambda: analyst.start_job_run(JobName=JOB['Name']), 'AccessDeniedException', 403)  # explicit deny
    # No allow on another job: refused before the job is looked up, so a missing job is refused alike.
    for name in ('other-etl', 'no-such-job'):
        refused(lambda: analyst.get_job_runs(JobName=name), 'AccessDeniedException', 403)
        refused(lambda: analyst.start_job_run(JobName=name), 'AccessDeniedException', 403)
    assert state(team) == before


def open_context(browser, team, viewport):
    context = browser.new_context(service_workers='block', viewport=viewport)
    outside = []

    def guard(route):
        parts = urlsplit(route.request.url)
        if parts.scheme == 'http' and parts.netloc == urlsplit(team.endpoint).netloc:
            route.continue_()
        else:
            outside.append(parts.hostname)
            route.abort()
    context.route('**/*', guard)
    assert context.request.post(team.endpoint + '/_simulator/login', form={'token': team.token}, max_redirects=0).status == 303
    return context, outside


def scalar_send(page, team, operation, payload):
    """Pick the operation's X-Amz-Target in the served reference, write the body and press Send once."""
    target = TARGET + operation
    page.goto(team.endpoint + '/_simulator/docs/catalog.html?api=glue')
    page.get_by_role('link', name='post /', exact=True).click()
    page.get_by_test_id('example-picker').click()
    page.get_by_role('option', name='X-Amz-Target: ' + target, exact=True).click()
    page.get_by_role('button', name='Test Request (post /)', exact=True).click()
    dialog = page.get_by_role('dialog').filter(has=page.get_by_role('button', name='Close Client', exact=True))
    area = dialog.get_by_role('region', name=re.compile('^Request: '))
    area.get_by_role('tab', name='Headers', exact=True).press('Enter')
    row = area.get_by_role('row', name=re.compile('^Include X-Amz-Target in request'))
    row.get_by_role('button', name=re.compile(r'^AWSGlue\.')).click()
    page.get_by_role('menuitem', name=target, exact=True).click()
    expect(row.get_by_role('checkbox')).to_be_checked()
    area.get_by_role('tab', name='Body', exact=True).press('Enter')
    editor = area.locator('.cm-content[contenteditable=true]:visible')
    editor.click()
    editor.press('ControlOrMeta+a')
    page.keyboard.insert_text(json.dumps(payload))
    with page.expect_response(lambda r: r.url == team.endpoint + '/' and r.request.method == 'POST') as sent:
        dialog.get_by_role('button', name=re.compile('^Send post request to ')).click()
    response = sent.value
    request = response.request
    assert request.header_value('x-amz-target') == target, operation
    assert request.header_value('cookie'), 'missing browser session'
    assert request.header_value('x-simulator-token') is None and request.post_data_json == payload
    assert response.status == 200, (response.status, response.text())
    page.keyboard.press('Escape')
    return response.json()


def browser_readback(browser, team):
    """The console starts a run and lists what the SDK lists; Scalar Send reads the same runs."""
    glue = team.client('glue')
    shots = Path(os.environ.get('GLUE_SCREENSHOTS', tempfile.gettempdir()))
    context, outside = open_context(browser, team, {'width': 1440, 'height': 960})
    errors = []
    try:
        page = context.new_page()
        page.on('pageerror', lambda error: errors.append(str(error)))
        page.goto(team.endpoint + '/_simulator/console/#/catalog')
        page.get_by_role('button', name=re.compile('^Catalog service')).click()
        page.get_by_role('option', name=re.compile('^AWS Glue')).first.click()
        expect(page.get_by_role('heading', name='Visual job runs', exact=True)).to_be_visible()
        page.get_by_role('button', name=re.compile('^Job')).last.click()
        page.get_by_role('option', name=JOB['Name'], exact=True).click()
        before = [r['Id'] for r in glue.get_job_runs(JobName=JOB['Name'])['JobRuns']]
        for run_id in before:
            expect(page.get_by_text(run_id, exact=True)).to_be_visible()
        with page.expect_response(lambda r: r.request.headers.get('x-amz-target') == TARGET + 'StartJobRun') as started:
            page.get_by_role('button', name='Start job run', exact=True).click()
        assert started.value.status == 200, started.value.text()
        console_run = started.value.json()['JobRunId']
        expect(page.get_by_text(console_run, exact=True).first).to_be_visible()
        after = [r['Id'] for r in glue.get_job_runs(JobName=JOB['Name'])['JobRuns']]
        assert after == [console_run] + before, (after, before)
        assert glue.get_job_run(JobName=JOB['Name'], RunId=console_run)['JobRun']['JobRunState'] == 'SUCCEEDED'
        assert output(team, console_run) == OUTPUT['a']
        page.screenshot(path=str(shots / 'glue-1440.png'))
        page.set_viewport_size({'width': 390, 'height': 844})
        for run_id in after:
            expect(page.get_by_text(run_id, exact=True).first).to_be_visible()
        assert page.locator('html').evaluate('el => el.scrollWidth <= window.innerWidth + 1')
        page.screenshot(path=str(shots / 'glue-390.png'))
        page.set_viewport_size({'width': 1440, 'height': 960})

        reference = context.new_page()
        reference.on('pageerror', lambda error: errors.append(str(error)))
        listed = scalar_send(reference, team, 'GetJobRuns', {'JobName': JOB['Name']})
        sdk = {k: v for k, v in glue.get_job_runs(JobName=JOB['Name']).items() if k != 'ResponseMetadata'}
        assert [r['Id'] for r in listed['JobRuns']] == [r['Id'] for r in sdk['JobRuns']] == after, (listed, sdk)
        assert [r['JobRunState'] for r in listed['JobRuns']] == [r['JobRunState'] for r in sdk['JobRuns']]
        # Timestamps leave the wire as epoch seconds and read back equal to what the SDK parsed.
        for wire, parsed in zip(listed['JobRuns'], sdk['JobRuns']):
            assert isinstance(wire['StartedOn'], (int, float)) and wire['StartedOn'] == parsed['StartedOn'].timestamp(), (wire, parsed)
        single = scalar_send(reference, team, 'GetJobRun', {'JobName': JOB['Name'], 'RunId': console_run})
        assert single['JobRun']['Id'] == console_run and single['JobRun']['JobRunState'] == 'SUCCEEDED', single
        sdk_run = glue.get_job_run(JobName=JOB['Name'], RunId=console_run)['JobRun']
        assert single['JobRun']['StartedOn'] == sdk_run['StartedOn'].timestamp()
        assert not outside and not errors, (outside, errors)
    finally:
        context.close()
    return console_run


def stop_team(team):
    if team.process is not None:
        team.stop()


def main():
    with tempfile.TemporaryDirectory() as directory, sync_playwright() as pw:
        teams = {}
        for key in ('a', 'b'):
            (Path(directory) / key).mkdir()
            teams[key] = Team(Path(directory) / key)
        with ExitStack() as cleanup:
            for team in teams.values():
                cleanup.callback(stop_team, team)
                team.start()
            assert teams['a'].token != teams['b'].token and teams['a'].database != teams['b'].database
            runs = {}
            for key, team in teams.items():
                prepare(team, key)
                run_id = team.client('glue').start_job_run(JobName=JOB['Name'])['JobRunId']
                assert output(team, run_id) == OUTPUT[key]
                runs[key] = run_id
            assert state(teams['a'])[0] == [(runs['a'], 'SUCCEEDED')] and state(teams['b'])[0] == [(runs['b'], 'SUCCEEDED')]

            # A token of team A is not accepted by team B's process; team A's run ID is unknown to team B.
            request = urllib.request.Request(teams['b'].endpoint + '/_simulator/health', headers={'X-Simulator-Token': teams['a'].token})
            try:
                urllib.request.urlopen(request, timeout=5)
                raise AssertionError("team B accepted the token of team A")
            except urllib.error.HTTPError as error:
                assert error.code == 401, error.code
            try:
                teams['b'].client('glue', token=teams['a'].token).get_job_runs(JobName=JOB['Name'])
                raise AssertionError("team B's Glue accepted the token of team A")
            except ClientError as error:
                assert error.response['ResponseMetadata']['HTTPStatusCode'] == 401, error.response
            refused(lambda: teams['b'].client('glue').get_job_run(JobName=JOB['Name'], RunId=runs['a']), 'EntityNotFoundException', 400)

            participant(teams['a'])

            # A client that disconnects in the middle of StartJobRun records no run and writes nothing;
            # the same request sent whole runs once.
            before = state(teams['a'])
            for wait_for_timeout in (False, True):
                status, head, body = dropped_start(teams['a'], wait_for_timeout=wait_for_timeout)
                assert status.startswith(b"HTTP/1.1 400"), status
                assert state(teams['a']) == before, (state(teams['a']), before)
            status, reply = whole_start(teams['a'], head, body)
            assert status == b'HTTP/1.1 200 OK', (status, reply)
            runs_a, keys_a = state(teams['a'])
            assert [r for r, _ in runs_a] == [reply['JobRunId'], runs['a']] and len(keys_a) == 2, (runs_a, keys_a)
            assert output(teams['a'], reply['JobRunId']) == OUTPUT['a']

            snapshot = {key: state(team) for key, team in teams.items()}
            for team in teams.values():
                team.stop()
                team.start()
            assert {key: state(team) for key, team in teams.items()} == snapshot
            assert output(teams['b'], runs['b']) == OUTPUT['b']

            with pw.chromium.launch(chromium_sandbox=os.environ.get('CHROMIUM_NO_SANDBOX') != '1',
                                    executable_path=os.environ.get('CHROMIUM_EXECUTABLE')) as browser:
                browser_readback(browser, teams['a'])

            # Deleting team A's job deletes its runs; team B's job and runs stay.
            teams['a'].client('glue').delete_job(JobName=JOB['Name'])
            refused(lambda: teams['a'].client('glue').get_job_run(JobName=JOB['Name'], RunId=runs['a']), 'EntityNotFoundException', 400)
            assert teams['a'].client('glue').list_jobs()['JobNames'] == []
            assert state(teams['b']) == snapshot['b']
            teams['b'].client('glue').delete_job(JobName=JOB['Name'])
            assert teams['b'].client('glue').list_jobs()['JobNames'] == []
    print('Glue two teams, token and run isolation, participant allow/deny, dropped StartJobRun, client timeout and retry, restart, '
          'console 1440x960 and 390x844, Scalar Send of GetJobRuns and GetJobRun, and cleanup passed.')


if __name__ == '__main__':
    main()
