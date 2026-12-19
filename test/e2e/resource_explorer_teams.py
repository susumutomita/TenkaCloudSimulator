"""Drive Resource Explorer over native inventory for two teams through boto3, the console and Scalar Send.

Each team is a separate simulator process with its own SQLite file and token
authority. The script checks: each team's search reports only its own S3
bucket, DynamoDB table and SQS queue (the same bucket name in both teams), a
token of the other team, a participant identity with allow, explicit deny and
default deny on views, a CreateView whose connection closes before the
announced body ends (nothing stored, retry stores once), a restart of both
teams, a Scalar Send readback of GetDefaultView and ListResources, the console
search panel at 1440x960 and 390x844, and cleanup.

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
from urllib.parse import urlsplit

from botocore.exceptions import ClientError
from playwright.sync_api import expect, sync_playwright

from aws_catalog import Team, refused

ROLE_TRUST = '{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":"sts:AssumeRole"}]}'
NATIVE_QUERY = 'service:s3,dynamodb,sqs'


def as_identity(team, token):
    view = Team.__new__(Team)
    view.__dict__.update(team.__dict__)
    view.token = token
    return view


def setup(team, key):
    """An index, a default view with tags and native resources of the team."""
    rex = team.client('resource-explorer-2')
    rex.create_index()
    view = rex.create_view(ViewName='all', IncludedProperties=[{'Name': 'tags'}])['View']['ViewArn']
    rex.associate_default_view(ViewArn=view)
    s3 = team.client('s3')
    s3.create_bucket(Bucket='rex-shared')
    s3.put_bucket_tagging(Bucket='rex-shared', Tagging={'TagSet': [{'Key': 'team', 'Value': key}]})
    if key == 'a':
        team.client('dynamodb').create_table(TableName='rex-orders', BillingMode='PAY_PER_REQUEST',
                                             AttributeDefinitions=[{'AttributeName': 'pk', 'AttributeType': 'S'}],
                                             KeySchema=[{'AttributeName': 'pk', 'KeyType': 'HASH'}])
    else:
        team.client('sqs').create_queue(QueueName='rex-jobs')
    return view


def native(team):
    """ARN, type and tags of every native resource the team's default view reports."""
    out = {}
    for page in team.client('resource-explorer-2').get_paginator('search').paginate(QueryString=NATIVE_QUERY, PaginationConfig={'PageSize': 1}):
        for item in page['Resources']:
            tags = {d['Key']: d['Value'] for p in item.get('Properties', []) for d in p['Data']}
            out[item['Arn']] = (item['ResourceType'], item['Region'], tags)
    return out


def interrupted_create_view(team, body):
    """Send a complete CreateView body, announce 20 bytes more than it holds, then close the connection."""
    parts = urlsplit(team.endpoint)
    head = (f'POST /CreateView HTTP/1.1\r\nHost: {parts.netloc}\r\n'
            f'X-Simulator-Token: {team.token}\r\nX-Simulator-Service: resource-explorer-2\r\nX-Simulator-Region: us-east-1\r\n'
            f'Content-Type: application/json\r\nContent-Length: {len(body) + 20}\r\nConnection: close\r\n\r\n')
    with socket.create_connection((parts.hostname, parts.port), timeout=5) as connection:
        connection.sendall(head.encode() + body)
        connection.shutdown(socket.SHUT_WR)
        reply = b''
        while chunk := connection.recv(65536):
            reply += chunk
    return reply.split(b'\r\n', 1)[0]


def view_names(team):
    rex = team.client('resource-explorer-2')
    return sorted(rex.get_view(ViewArn=arn)['View']['ViewArn'].split('/')[1] for arn in rex.list_views()['Views'])


def denial(team, view):
    """A participant identity gets exactly what its policy allows on each view."""
    rex = team.client('resource-explorer-2')
    allowed = rex.create_view(ViewName='allowed')['View']['ViewArn']
    denied = rex.create_view(ViewName='denied')['View']['ViewArn']
    team.control('PUT', '/_simulator/v1/iam/principals/explorer/policy', {'Version': '2012-10-17', 'Statement': [
        {'Effect': 'Allow', 'Action': 'resource-explorer-2:Search', 'Resource': [allowed, denied]},
        {'Effect': 'Deny', 'Action': 'resource-explorer-2:Search', 'Resource': denied}]})
    token = team.control('POST', '/_simulator/v1/access', {'Principal': 'explorer'})['AccessToken']
    limited = as_identity(team, token).client('resource-explorer-2')
    found = [r['Arn'] for r in limited.search(QueryString='service:s3', ViewArn=allowed)['Resources']]
    assert found == ['arn:aws:s3:::rex-shared'], found
    refused('AccessDeniedException', lambda: limited.search(QueryString='service:s3', ViewArn=denied), 403)  # explicit deny
    refused('AccessDeniedException', lambda: limited.search(QueryString='service:s3', ViewArn=view), 403)  # no allow
    refused('UnauthorizedException', lambda: limited.search(QueryString='service:s3'), 401)  # default view, no allow
    refused('AccessDeniedException', lambda: limited.delete_view(ViewArn=allowed), 403)
    assert 'allowed' in view_names(team)
    rex.delete_view(ViewArn=allowed)
    rex.delete_view(ViewArn=denied)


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


def scalar_send(page, operation):
    """Open the operation's Test Request in the served reference and press Send once."""
    page.get_by_text(operation, exact=True).first.click()
    page.get_by_role('button', name='Test Request (post /' + operation + ')', exact=True).click()
    expect(page.get_by_text('X-Simulator-Service').first).to_be_visible()
    page.wait_for_timeout(500)
    with page.expect_response(lambda r: r.request.method == 'POST' and urlsplit(r.url).path == '/' + operation) as pending:
        page.get_by_role('button', name=re.compile('^Send post request to ')).click()
    response = pending.value
    headers = response.request.all_headers()
    assert headers['x-simulator-service'] == 'resource-explorer-2' and headers.get('cookie'), headers
    assert {'x-simulator-token', 'authorization'}.isdisjoint(headers), headers
    assert response.status == 200, (response.status, response.text())
    page.keyboard.press('Escape')
    return response.request.post_data, response.json()


def choose(page, label, option):
    page.get_by_role('button', name=re.compile('^' + re.escape(label))).click()
    page.get_by_role('option', name=re.compile('^' + re.escape(option))).first.click()


def browser_readback(browser, team, view):
    """The console and the Scalar reference read the same stored inventory the SDK wrote."""
    sdk = team.client('resource-explorer-2').list_resources(Filters={'FilterString': 'service:s3'})
    shots = Path(os.environ.get('RESOURCE_EXPLORER_SCREENSHOTS', tempfile.gettempdir()))
    context, outside = browser_context(browser, team, {'width': 1440, 'height': 960})
    errors = []
    try:
        reference = context.new_page()
        reference.on('pageerror', lambda error: errors.append(str(error)))
        reference.goto(team.endpoint + '/_simulator/docs/catalog.html?api=resource-explorer-2')
        body, answer = scalar_send(reference, 'GetDefaultView')
        assert not body and answer == {'ViewArn': view}, (body, answer)
        body, answer = scalar_send(reference, 'ListResources')
        assert json.loads(body) == {'Filters': {'FilterString': 'service:s3'}}, body
        assert [(r['Arn'], r['ResourceType'], r['Region']) for r in answer['Resources']] == \
            [(r['Arn'], r['ResourceType'], r['Region']) for r in sdk['Resources']] == [('arn:aws:s3:::rex-shared', 's3:bucket', 'us-east-1')]
        assert answer['ViewArn'] == sdk['ViewArn'] == view
        reference.close()

        page = context.new_page()
        page.on('pageerror', lambda error: errors.append(str(error)))
        page.goto(team.endpoint + '/_simulator/console/#/catalog')
        choose(page, 'Catalog service', 'AWS Resource Explorer')
        page.get_by_label('Query').fill(NATIVE_QUERY)
        page.get_by_role('button', name='Search', exact=True).click()
        expect(page.get_by_text('arn:aws:s3:::rex-shared', exact=True)).to_be_visible()
        expect(page.get_by_text('arn:aws:dynamodb:us-east-1:000000000000:table/rex-orders', exact=True)).to_be_visible()
        expect(page.get_by_text('team=a', exact=True)).to_be_visible()
        page.screenshot(path=str(shots / 'resource-explorer-1440.png'))
        page.set_viewport_size({'width': 390, 'height': 844})
        expect(page.get_by_text('arn:aws:s3:::rex-shared', exact=True)).to_be_visible()
        assert page.locator('html').evaluate('el => el.scrollWidth <= window.innerWidth + 1')
        page.screenshot(path=str(shots / 'resource-explorer-390.png'))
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
            views = {key: setup(team, key) for key, team in teams.items()}
            expected = {
                'a': {'arn:aws:s3:::rex-shared': ('s3:bucket', 'us-east-1', {'team': 'a'}),
                      'arn:aws:dynamodb:us-east-1:000000000000:table/rex-orders': ('dynamodb:table', 'us-east-1', {})},
                'b': {'arn:aws:s3:::rex-shared': ('s3:bucket', 'us-east-1', {'team': 'b'}),
                      'arn:aws:sqs:us-east-1:000000000000:rex-jobs': ('sqs:queue', 'us-east-1', {})},
            }
            assert {key: native(team) for key, team in teams.items()} == expected

            # A token of team A is not accepted by team B's process.
            try:
                as_identity(teams['b'], teams['a'].token).client('resource-explorer-2').search(QueryString='service:s3')
                raise AssertionError('team B accepted the token of team A')
            except ClientError as error:
                assert error.response['ResponseMetadata']['HTTPStatusCode'] == 401, error.response

            denial(teams['a'], views['a'])

            # A CreateView whose connection closes early stores nothing; the same request then stores one view.
            body = b'{"ViewName":"interrupted"}'
            status = interrupted_create_view(teams['a'], body)
            assert status.startswith(b'HTTP/1.1 400'), status
            assert view_names(teams['a']) == ['all']
            teams['a'].client('resource-explorer-2').create_view(ViewName='interrupted')
            assert view_names(teams['a']) == ['all', 'interrupted']

            before = {key: native(team) for key, team in teams.items()}
            for team in teams.values():
                team.stop()
                team.start()
            assert {key: native(team) for key, team in teams.items()} == before == expected

            with pw.chromium.launch(chromium_sandbox=os.environ.get('CHROMIUM_NO_SANDBOX') != '1',
                                    executable_path=os.environ.get('CHROMIUM_EXECUTABLE')) as browser:
                browser_readback(browser, teams['a'], views['a'])

            # Deleting team A's resources leaves team B's inventory in place.
            a = teams['a']
            a.client('s3').delete_bucket(Bucket='rex-shared')
            a.client('dynamodb').delete_table(TableName='rex-orders')
            assert native(a) == {}
            assert native(teams['b']) == expected['b']
            b = teams['b']
            b.client('s3').delete_bucket(Bucket='rex-shared')
            b.client('sqs').delete_queue(QueueUrl=b.client('sqs').get_queue_url(QueueName='rex-jobs')['QueueUrl'])
            assert native(b) == {}
            for team in teams.values():
                rex = team.client('resource-explorer-2')
                for arn in rex.list_views()['Views']:
                    rex.delete_view(ViewArn=arn)
                rex.delete_index(Arn=rex.get_index()['Arn'])
        finally:
            for team in teams.values():
                if team.process:
                    team.stop()
    print('Resource Explorer two teams over native S3, DynamoDB and SQS inventory, foreign token, identity allow/deny, '
          'interrupted CreateView and retry, restart, Scalar Send, console 1440x960 and 390x844, and cleanup passed.')


if __name__ == '__main__':
    main()
