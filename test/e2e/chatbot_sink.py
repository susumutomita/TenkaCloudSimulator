"""Drive Amazon Q Developer in chat applications (AWS Chatbot) for two teams through boto3, the console and Scalar Send.

Each team is a separate simulator process with its own SQLite file and token
authority. The script checks: an SNS topic and an Amazon Chime webhook
configuration per team with the same names, local notifications recorded for
the configuration that names the topic and for no other, a token of the other
team, a participant identity with allow, explicit deny and no allow on
iam:PassRole, a publication whose connection closes before the announced body
ends (nothing recorded, retry recorded once), an update that drops the topic,
a restart of both teams, a Scalar Send readback of
DescribeChimeWebhookConfigurations, the console panel at 1440x960 and
390x844, the operations kept at 501, and cleanup.

Run by hand against dist/tenkacloud-simulator (CI does not run this script).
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
from pathlib import Path
from urllib.parse import urlencode, urlsplit

from botocore.exceptions import ClientError
from playwright.sync_api import expect, sync_playwright

from aws_catalog import Team, refused

ROLE = 'arn:aws:iam::000000000000:role/chat-notify'
WEBHOOK = 'https://hooks.chime.aws/incomingwebhooks/local-room?token=local-only'


def as_identity(team, token):
    view = Team.__new__(Team)
    view.__dict__.update(team.__dict__)
    view.token = token
    return view


def config_arn(name):
    return 'arn:aws:chatbot::000000000000:chat-configuration/chime-webhook/' + name


def notifications(team, name, token=None):
    """The messages a configuration received, newest first, read through the operator sink."""
    request = urllib.request.Request(team.endpoint + '/_simulator/v1/chatbot/sink/chime-webhook/' + name + '/notifications',
                                     headers={'X-Simulator-Token': token or team.token})
    with urllib.request.urlopen(request, timeout=5) as response:
        body = json.loads(response.read())
    assert isinstance(body['truncated'], bool)
    return [item['message'] for item in body['notifications']]


def sink_status(team, name, token=None):
    try:
        notifications(team, name, token)
        return 200
    except urllib.error.HTTPError as error:
        return error.code


def setup(team, key):
    sns = team.client('sns')
    topic = sns.create_topic(Name='team-alerts')['TopicArn']
    other = sns.create_topic(Name='team-other')['TopicArn']
    chat = team.client('chatbot')
    created = chat.create_chime_webhook_configuration(
        ConfigurationName='ops-room', WebhookDescription='ops/' + key, WebhookUrl=WEBHOOK, SnsTopicArns=[topic],
        IamRoleArn=ROLE, Tags=[{'TagKey': 'team', 'TagValue': key}])['WebhookConfiguration']
    assert created['ChatConfigurationArn'] == config_arn('ops-room') and created['State'] == 'ENABLED' and 'WebhookUrl' not in created
    chat.create_chime_webhook_configuration(ConfigurationName='quiet-room', WebhookDescription='quiet', WebhookUrl=WEBHOOK,
                                            SnsTopicArns=[other], IamRoleArn=ROLE)
    return topic, other


def interrupted_publish(team, topic):
    """Send a complete Publish form, announce 20 bytes more than it holds, then close the connection."""
    parts = urlsplit(team.endpoint)
    body = urlencode({'Action': 'Publish', 'Version': '2010-03-31', 'TopicArn': topic, 'Message': 'cut off'}).encode()
    head = (f'POST / HTTP/1.1\r\nHost: {parts.netloc}\r\nX-Simulator-Token: {team.token}\r\nX-Simulator-Service: sns\r\n'
            f'X-Simulator-Region: us-east-1\r\nContent-Type: application/x-www-form-urlencoded\r\n'
            f'Content-Length: {len(body) + 20}\r\nConnection: close\r\n\r\n')
    with socket.create_connection((parts.hostname, parts.port), timeout=5) as connection:
        connection.sendall(head.encode() + body)
        connection.shutdown(socket.SHUT_WR)
        reply = b''
        while chunk := connection.recv(65536):
            reply += chunk
    return reply.split(b'\r\n', 1)[0]


def denial(team):
    """A participant identity needs iam:PassRole on the role, and a refused create stores nothing."""
    team.control('PUT', '/_simulator/v1/iam/principals/chat-admin/policy', {'Version': '2012-10-17', 'Statement': [
        {'Effect': 'Allow', 'Action': ['chatbot:*', 'sns:*'], 'Resource': '*'},
        {'Effect': 'Allow', 'Action': 'iam:PassRole', 'Resource': [ROLE, 'arn:aws:iam::000000000000:role/denied']},
        {'Effect': 'Deny', 'Action': 'iam:PassRole', 'Resource': 'arn:aws:iam::000000000000:role/denied'}]})
    token = team.control('POST', '/_simulator/v1/access', {'Principal': 'chat-admin'})['AccessToken']
    chat = as_identity(team, token).client('chatbot')

    def create(name, role):
        return lambda: chat.create_chime_webhook_configuration(ConfigurationName=name, WebhookDescription='d', WebhookUrl=WEBHOOK,
                                                               SnsTopicArns=['arn:aws:sns:us-east-1:000000000000:team-alerts'], IamRoleArn=role)
    refused('AccessDeniedException', create('denied-room', 'arn:aws:iam::000000000000:role/denied'), 403)  # explicit deny
    refused('AccessDeniedException', create('other-room', 'arn:aws:iam::000000000000:role/other'), 403)  # no allow
    names = [c['ConfigurationName'] for c in team.client('chatbot').describe_chime_webhook_configurations()['WebhookConfigurations']]
    assert sorted(names) == ['ops-room', 'quiet-room'], names
    create('allowed-room', ROLE)()
    chat.delete_chime_webhook_configuration(ChatConfigurationArn=config_arn('allowed-room'))
    assert sink_status(team, 'ops-room', token) == 403  # the sink is operator-only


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


def choose(page, label, option):
    page.get_by_role('button', name=re.compile('^' + re.escape(label))).click()
    page.get_by_role('option', name=re.compile('^' + re.escape(option))).first.click()


def browser_readback(browser, team, expected):
    """The console and the Scalar reference read the same stored state the SDK wrote."""
    sdk = team.client('chatbot').describe_chime_webhook_configurations()['WebhookConfigurations']
    shots = Path(os.environ.get('CHATBOT_SCREENSHOTS', tempfile.gettempdir()))
    context, outside = browser_context(browser, team, {'width': 1440, 'height': 960})
    errors = []
    try:
        reference = context.new_page()
        reference.on('pageerror', lambda error: errors.append(str(error)))
        reference.goto(team.endpoint + '/_simulator/docs/catalog.html?api=chatbot')
        reference.get_by_text('DescribeChimeWebhookConfigurations', exact=True).first.click()
        reference.get_by_role('button', name='Test Request (post /describe-chime-webhook-configurations)', exact=True).click()
        expect(reference.get_by_text('X-Simulator-Service').first).to_be_visible()
        reference.wait_for_timeout(500)
        with reference.expect_response(lambda r: r.request.method == 'POST' and urlsplit(r.url).path == '/describe-chime-webhook-configurations') as pending:
            reference.get_by_role('button', name=re.compile('^Send post request to ')).click()
        response = pending.value
        headers = response.request.all_headers()
        assert headers['x-simulator-service'] == 'chatbot' and headers.get('cookie'), headers
        assert {'x-simulator-token', 'authorization'}.isdisjoint(headers), headers
        assert response.status == 200, (response.status, response.text())
        assert json.loads(response.request.post_data) == {}
        assert response.json()['WebhookConfigurations'] == sdk, (response.json(), sdk)
        reference.close()

        page = context.new_page()
        page.on('pageerror', lambda error: errors.append(str(error)))
        page.goto(team.endpoint + '/_simulator/console/#/catalog')
        choose(page, 'Catalog service', 'AWS Chatbot')
        page.get_by_label('Configuration name').fill('ops-room')
        page.get_by_role('button', name='Load notifications', exact=True).click()
        for message in expected:
            expect(page.get_by_role('cell', name=message, exact=True)).to_be_visible()
        page.screenshot(path=str(shots / 'chatbot-1440.png'))
        page.set_viewport_size({'width': 390, 'height': 844})
        expect(page.get_by_role('cell', name=expected[0], exact=True)).to_be_visible()
        assert page.locator('html').evaluate('el => el.scrollWidth <= window.innerWidth + 1')
        page.screenshot(path=str(shots / 'chatbot-390.png'))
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
            topics = {key: setup(team, key) for key, team in teams.items()}
            for key, team in teams.items():
                sns = team.client('sns')
                sns.publish(TopicArn=topics[key][0], Message='cpu high ' + key, Subject='Alarm')
                sns.publish(TopicArn=topics[key][1], Message='quiet ' + key)
            # Each team's configuration received only its own team's message on its own topic.
            for key, team in teams.items():
                assert notifications(team, 'ops-room') == ['cpu high ' + key]
                assert notifications(team, 'quiet-room') == ['quiet ' + key]

            # A token of team A is not accepted by team B's process.
            try:
                as_identity(teams['b'], teams['a'].token).client('chatbot').describe_chime_webhook_configurations()
                raise AssertionError('team B accepted the token of team A')
            except ClientError as error:
                assert error.response['ResponseMetadata']['HTTPStatusCode'] == 401, error.response
            assert sink_status(teams['b'], 'ops-room', teams['a'].token) == 401

            a = teams['a']
            denial(a)
            # A publication cut off before its body ends records nothing; the retry is recorded once.
            status = interrupted_publish(a, topics['a'][0])
            assert status.startswith(b'HTTP/1.1 400'), status
            assert notifications(a, 'ops-room') == ['cpu high a']
            a.client('sns').publish(TopicArn=topics['a'][0], Message='cut off')
            assert notifications(a, 'ops-room') == ['cut off', 'cpu high a']
            # Dropping the topic stops new notifications and keeps the received ones.
            a.client('chatbot').update_chime_webhook_configuration(ChatConfigurationArn=config_arn('ops-room'), SnsTopicArns=[topics['a'][1]])
            a.client('sns').publish(TopicArn=topics['a'][0], Message='after update')
            a.client('sns').publish(TopicArn=topics['a'][1], Message='now on other')
            expected = ['now on other', 'cut off', 'cpu high a']
            assert notifications(a, 'ops-room') == expected

            for team in teams.values():
                team.stop()
                team.start()
            assert notifications(a, 'ops-room') == expected
            assert notifications(teams['b'], 'ops-room') == ['cpu high b']

            refused('UnknownOperationException', lambda: a.client('chatbot').describe_slack_workspaces(), 501)
            refused('UnknownOperationException', lambda: a.client('chatbot').list_associations(ChatConfiguration=config_arn('ops-room')), 501)

            with pw.chromium.launch(chromium_sandbox=os.environ.get('CHROMIUM_NO_SANDBOX') != '1',
                                    executable_path=os.environ.get('CHROMIUM_EXECUTABLE')) as browser:
                browser_readback(browser, a, expected)

            # Deleting team A's configurations leaves team B's in place.
            for name in ('ops-room', 'quiet-room'):
                a.client('chatbot').delete_chime_webhook_configuration(ChatConfigurationArn=config_arn(name))
                assert sink_status(a, name) == 404
            assert a.client('chatbot').describe_chime_webhook_configurations()['WebhookConfigurations'] == []
            assert notifications(teams['b'], 'ops-room') == ['cpu high b']
            b = teams['b']
            for name in ('ops-room', 'quiet-room'):
                b.client('chatbot').delete_chime_webhook_configuration(ChatConfigurationArn=config_arn(name))
            for key, team in teams.items():
                for topic in topics[key]:
                    team.client('sns').delete_topic(TopicArn=topic)
        finally:
            for team in teams.values():
                if team.process:
                    team.stop()
    print('Chatbot two teams with local SNS notifications, foreign token, PassRole allow/deny, interrupted publication and retry, '
          'topic update, restart, 501 refusals, Scalar Send, console 1440x960 and 390x844, and cleanup passed.')


if __name__ == '__main__':
    main()
