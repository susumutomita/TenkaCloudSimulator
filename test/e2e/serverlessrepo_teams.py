"""Drive nested applications and organization unsharing for two teams through boto3, the console and Scalar Send.

Each team is a separate simulator process with its own SQLite file and token
authority. The script checks: separate state with the same application name,
ListApplicationDependencies with paging and a pinned version, a refused nested
Location that stores nothing, UnshareApplication by the management account of
the team's own organization and the refusal to share with it again, a
participant identity with allow, explicit deny and default deny, a token of the
other team, two requests whose connection closes before the announced body ends
(nothing is stored, and the same request then succeeds once), a restart of both
teams, a Scalar Send readback of ListApplicationDependencies and
GetApplicationPolicy, the console panel at 1440x960 and 390x844, and cleanup.
The CloudFormation hand-off operations stay refused with HTTP 501.

Run by hand against dist/tenkacloud-simulator (CI does not run this script).
Needs boto3, playwright and a Chromium binary (CHROMIUM_EXECUTABLE;
CHROMIUM_NO_SANDBOX=1 when running as root).
"""
import json
import os
import re
import socket
import tempfile
from pathlib import Path
from urllib.parse import quote, urlsplit

from botocore.exceptions import ClientError
from playwright.sync_api import expect, sync_playwright

from aws_catalog import Team, refused

ACCOUNT = '000000000000'


def nested(*pairs):
    """A JSON template nesting each (logical ID, application name, version) and one packaged template URL."""
    resources = {logical: {'Type': 'AWS::Serverless::Application', 'Properties': {'Location': {
        'ApplicationId': f'arn:aws:serverlessrepo:us-east-1:111111111111:applications/{name}', 'SemanticVersion': version}}}
        for logical, name, version in pairs}
    resources['Packaged'] = {'Type': 'AWS::Serverless::Application', 'Properties': {'Location': 'https://example.invalid/t.yaml'}}
    return json.dumps({'Transform': 'AWS::Serverless-2016-10-31', 'Resources': resources})


def dependencies(sdk, arn, **kwargs):
    """Every nested application of a version, following NextToken one item at a time."""
    found, token = [], None
    while True:
        page = sdk.list_application_dependencies(ApplicationId=arn, MaxItems=1, **({'NextToken': token} if token else {}), **kwargs)
        found += [(d['ApplicationId'].rsplit('/', 1)[1], d['SemanticVersion']) for d in page['Dependencies']]
        token = page.get('NextToken')
        if not token:
            return found


def policy(sdk, arn):
    try:
        return sdk.get_application_policy(ApplicationId=arn)['Statements']
    except ClientError as error:
        assert error.response['Error']['Code'] == 'NotFoundException', error.response
        return None


def interrupted(team, method, path, body):
    """Send a complete, valid request body, announce 20 bytes more than it holds, then close the connection."""
    head = (f'{method} {path} HTTP/1.1\r\nHost: 127.0.0.1:{team.port}\r\nX-Simulator-Token: {team.token}\r\n'
            f'X-Simulator-Service: serverlessrepo\r\nX-Simulator-Region: us-east-1\r\nContent-Type: application/json\r\n'
            f'Content-Length: {len(body) + 20}\r\nConnection: close\r\n\r\n')
    with socket.create_connection(('127.0.0.1', team.port), timeout=5) as connection:
        connection.sendall(head.encode() + body)
        connection.shutdown(socket.SHUT_WR)
        reply = b''
        while chunk := connection.recv(65536):
            reply += chunk
    return reply.split(b'\r\n', 1)[0]


def build(team, name, pairs):
    """An application with an empty first version and a second version that nests pairs."""
    sdk = team.client('serverlessrepo')
    arn = sdk.create_application(Name=name, Author='team-author', Description='nested applications',
                                 SemanticVersion='1.0.0', TemplateBody='{"Resources":{"T":{"Type":"AWS::SNS::Topic"}}}')['ApplicationId']
    version = sdk.create_application_version(ApplicationId=arn, SemanticVersion='2.0.0', TemplateBody=nested(*pairs))
    assert version['RequiredCapabilities'] == ['CAPABILITY_AUTO_EXPAND'], version
    return arn


def sharing(team, arn):
    """Share with the team's own organization, unshare it, and check it cannot be shared again."""
    sdk = team.client('serverlessrepo')
    org = team.client('organizations').create_organization(FeatureSet='ALL')['Organization']['Id']
    statements = [{'StatementId': 'org', 'Principals': ['*'], 'PrincipalOrgIDs': [org], 'Actions': ['Deploy', 'UnshareApplication']},
                  {'StatementId': 'account', 'Principals': ['111111111111'], 'Actions': ['GetApplication']}]
    sdk.put_application_policy(ApplicationId=arn, Statements=statements)
    refused('BadRequestException', lambda: sdk.unshare_application(ApplicationId=arn, OrganizationId='o-otherorg001'), 400)
    assert policy(sdk, arn) == statements
    return sdk, org, statements


def denial(team, arn, org, statements):
    """A participant identity gets exactly what its policy allows on the application."""
    team.control('PUT', '/_simulator/v1/iam/principals/sar-reader/policy', {'Version': '2012-10-17', 'Statement': [
        {'Effect': 'Allow', 'Action': ['serverlessrepo:ListApplicationDependencies', 'serverlessrepo:UnshareApplication'], 'Resource': '*'},
        {'Effect': 'Deny', 'Action': 'serverlessrepo:UnshareApplication', 'Resource': arn}]})
    token = team.control('POST', '/_simulator/v1/access', {'Principal': 'sar-reader'})['AccessToken']
    limited = team.client('serverlessrepo', token=token)
    assert dependencies(limited, arn) == [('delta', '4.0.0')]
    refused('AccessDeniedException', lambda: limited.unshare_application(ApplicationId=arn, OrganizationId=org), 403)  # explicit deny
    refused('AccessDeniedException', lambda: limited.get_application_policy(ApplicationId=arn), 403)  # no allow
    refused('AccessDeniedException', lambda: limited.list_application_versions(ApplicationId=arn), 403)  # no allow
    assert policy(team.client('serverlessrepo'), arn) == statements


def scalar_send(page, team, operation, path_suffix, arn):
    """Open the operation's Test Request in the served reference, fill applicationId, include the service header and Send."""
    page.get_by_text(operation, exact=True).first.click()
    page.get_by_role('button', name='Test Request (get /applications/{applicationId}' + path_suffix + ')', exact=True).click()
    page.get_by_role('checkbox', name='Include applicationId in request').wait_for()
    page.locator('[contenteditable=true]').nth(1).click()
    page.keyboard.type(arn)
    page.get_by_role('checkbox', name='Include X-Simulator-Service in request').check()
    page.wait_for_timeout(300)
    target = team.endpoint + '/applications/' + quote(arn, safe='') + path_suffix
    with page.expect_response(lambda r: r.url == target and r.request.method == 'GET') as pending:
        page.get_by_role('button', name=re.compile('^Send get request to ')).click()
    response = pending.value
    request = response.request
    assert request.header_value('x-simulator-service') == 'serverlessrepo', request.all_headers()
    assert request.header_value('cookie') and not request.header_value('x-simulator-token') and not request.header_value('authorization')
    assert response.status == 200, (response.status, response.text())
    page.get_by_role('button', name='Close Client', exact=True).click()
    return response.json()


def browser_context(browser, team, viewport):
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


def browser_readback(browser, team, arn, statements):
    """The console and the Scalar reference read the same stored state the SDK wrote."""
    context, outside = browser_context(browser, team, {'width': 1440, 'height': 960})
    errors = []
    shots = Path(os.environ.get('SERVERLESSREPO_SCREENSHOTS', tempfile.gettempdir()))
    try:
        reference = context.new_page()
        reference.on('pageerror', lambda error: errors.append(str(error)))
        reference.goto(team.endpoint + '/_simulator/docs/catalog.html?api=serverlessrepo')
        listed = scalar_send(reference, team, 'ListApplicationDependencies', '/dependencies', arn)
        assert [(d['applicationId'].rsplit('/', 1)[1], d['semanticVersion']) for d in listed['dependencies']] == [('beta', '2.0.0'), ('alpha', '1.0.0')], listed
        read = scalar_send(reference, team, 'GetApplicationPolicy', '/policy', arn)
        assert [s.get('statementId') for s in read['statements']] == [s['StatementId'] for s in statements], read
        reference.close()

        page = context.new_page()
        page.on('pageerror', lambda error: errors.append(str(error)))
        page.goto(team.endpoint + '/_simulator/console/#/catalog')
        page.get_by_role('button', name=re.compile('^Catalog service')).click()
        page.get_by_role('option', name=re.compile('^AWS Serverless Application Repository')).first.click()
        page.get_by_role('link', name='shared-name', exact=True).first.click()
        table = page.get_by_role('table', name='Nested applications')
        expect(table.get_by_text('arn:aws:serverlessrepo:us-east-1:111111111111:applications/beta', exact=True)).to_be_visible()
        expect(table.get_by_text('arn:aws:serverlessrepo:us-east-1:111111111111:applications/alpha', exact=True)).to_be_visible()
        expect(page.get_by_role('table', name='Application versions').get_by_text('2.0.0', exact=True)).to_be_visible()
        page.screenshot(path=str(shots / 'serverlessrepo-1440.png'), full_page=True)
        page.set_viewport_size({'width': 390, 'height': 844})
        expect(table.get_by_text('2.0.0', exact=True).first).to_be_visible()
        assert page.locator('html').evaluate('el => el.scrollWidth <= window.innerWidth + 1')
        page.screenshot(path=str(shots / 'serverlessrepo-390.png'), full_page=True)
        assert not outside and not errors, (outside, errors)
    finally:
        context.close()


def main():
    with tempfile.TemporaryDirectory() as directory, sync_playwright() as pw:
        teams = {}
        for key in ('a', 'b'):
            (Path(directory) / key).mkdir()
            teams[key] = Team(Path(directory) / key)
        try:
            for team in teams.values():
                team.start()
            assert teams['a'].token != teams['b'].token and teams['a'].database != teams['b'].database
            # The same application name in both teams holds each team's own templates.
            arns = {'a': build(teams['a'], 'shared-name', [('Second', 'alpha', '1.0.0'), ('First', 'beta', '2.0.0')]),
                    'b': build(teams['b'], 'shared-name', [('Only', 'gamma', '3.0.0')])}
            assert arns['a'] == arns['b'] == f'arn:aws:serverlessrepo:us-east-1:{ACCOUNT}:applications/shared-name'
            arn = arns['a']
            a, b = teams['a'].client('serverlessrepo'), teams['b'].client('serverlessrepo')
            assert dependencies(a, arn) == [('beta', '2.0.0'), ('alpha', '1.0.0')]
            assert dependencies(b, arn) == [('gamma', '3.0.0')]
            assert dependencies(a, arn, SemanticVersion='1.0.0') == []
            refused('NotFoundException', lambda: a.list_application_dependencies(ApplicationId=arn, SemanticVersion='9.9.9'), 404)
            refused('NotFoundException', lambda: teams['a'].client('serverlessrepo', region='ap-northeast-1').list_application_dependencies(ApplicationId=arn), 404)
            # A token of team A is not accepted by team B's process.
            try:
                teams['b'].client('serverlessrepo', token=teams['a'].token).list_application_dependencies(ApplicationId=arn)
                raise AssertionError('team B accepted the token of team A')
            except ClientError as error:
                assert error.response['ResponseMetadata']['HTTPStatusCode'] == 401, error.response
            # A nested application without a readable Location stores nothing.
            refused('BadRequestException', lambda: a.create_application_version(
                ApplicationId=arn, SemanticVersion='3.0.0', TemplateBody='{"Resources":{"N":{"Type":"AWS::Serverless::Application","Properties":{"Location":{"Fn::If":["C","a","b"]}}}}}'), 400)
            assert [v['SemanticVersion'] for v in a.list_application_versions(ApplicationId=arn)['Versions']] == ['1.0.0', '2.0.0']
            # A version whose connection closes before the announced body ends is not stored; resent, it is stored once.
            body = json.dumps({'templateBody': nested(('Late', 'delta', '4.0.0'))}).encode()
            path = '/applications/' + quote(arn, safe='') + '/versions/3.0.0'
            status = interrupted(teams['a'], 'PUT', path, body)
            assert status.startswith(b'HTTP/1.1 400'), status
            assert [v['SemanticVersion'] for v in a.list_application_versions(ApplicationId=arn)['Versions']] == ['1.0.0', '2.0.0']
            a.create_application_version(ApplicationId=arn, SemanticVersion='3.0.0', TemplateBody=nested(('Late', 'delta', '4.0.0')))
            refused('ConflictException', lambda: a.create_application_version(ApplicationId=arn, SemanticVersion='3.0.0', TemplateBody=nested()), 409)
            assert dependencies(a, arn) == [('delta', '4.0.0')]
            assert dependencies(a, arn, SemanticVersion='2.0.0') == [('beta', '2.0.0'), ('alpha', '1.0.0')]

            sdk, org, statements = sharing(teams['a'], arn)
            denial(teams['a'], arn, org, statements)
            # An unshare whose connection closes early changes nothing; resent, it removes the organization once.
            status = interrupted(teams['a'], 'POST', '/applications/' + quote(arn, safe='') + '/unshare', json.dumps({'organizationId': org}).encode())
            assert status.startswith(b'HTTP/1.1 400'), status
            assert policy(sdk, arn) == statements
            sdk.unshare_application(ApplicationId=arn, OrganizationId=org)
            remaining = [statements[1]]
            assert policy(sdk, arn) == remaining
            refused('NotFoundException', lambda: sdk.unshare_application(ApplicationId=arn, OrganizationId=org), 404)
            refused('BadRequestException', lambda: sdk.put_application_policy(ApplicationId=arn, Statements=statements), 400)
            assert policy(sdk, arn) == remaining
            # Team B has no organization: its account manages none, and its policy is untouched.
            refused('BadRequestException', lambda: b.unshare_application(ApplicationId=arn, OrganizationId=org), 400)
            assert policy(b, arn) is None

            # The CloudFormation hand-off stays refused.
            for operation, arguments in {'create_cloud_formation_change_set': dict(ApplicationId=arn, StackName='s'),
                                         'create_cloud_formation_template': dict(ApplicationId=arn),
                                         'get_cloud_formation_template': dict(ApplicationId=arn, TemplateId='00000000-0000-0000-0000-000000000000')}.items():
                refused('UnknownOperationException', lambda: getattr(a, operation)(**arguments), 501)

            for team in teams.values():
                team.stop()
                team.start()
            a, b = teams['a'].client('serverlessrepo'), teams['b'].client('serverlessrepo')
            assert dependencies(a, arn) == [('delta', '4.0.0')] and dependencies(b, arn) == [('gamma', '3.0.0')]
            assert policy(a, arn) == remaining
            refused('BadRequestException', lambda: a.put_application_policy(ApplicationId=arn, Statements=statements), 400)

            # The console reads the version that nests beta and alpha; make it the latest again in a fresh application.
            a.delete_application(ApplicationId=arn)
            arn = build(teams['a'], 'shared-name', [('Second', 'alpha', '1.0.0'), ('First', 'beta', '2.0.0')])
            # Deleting the application dropped the unshare record with it.
            a.put_application_policy(ApplicationId=arn, Statements=statements)
            with pw.chromium.launch(chromium_sandbox=os.environ.get('CHROMIUM_NO_SANDBOX') != '1',
                                    executable_path=os.environ.get('CHROMIUM_EXECUTABLE')) as browser:
                browser_readback(browser, teams['a'], arn, statements)

            # Cleanup leaves the other team's application in place.
            a.delete_application(ApplicationId=arn)
            refused('NotFoundException', lambda: a.list_application_dependencies(ApplicationId=arn), 404)
            assert a.list_applications()['Applications'] == []
            assert dependencies(b, arn) == [('gamma', '3.0.0')]
            b.delete_application(ApplicationId=arn)
            assert b.list_applications()['Applications'] == []
        finally:
            for team in teams.values():
                if team.process:
                    team.stop()
    print('Serverless Application Repository two teams: nested applications with paging, refused and interrupted writes and retry, '
          'unshare by the management account and no reshare, identity allow/deny, restart, Scalar Send, console 1440x960 and 390x844, '
          'hand-off 501 and cleanup passed.')


if __name__ == '__main__':
    main()
