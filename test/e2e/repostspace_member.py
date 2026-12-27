"""Exercise private channel membership using boto3, two local teams and a participant browser."""
from contextlib import closing, contextmanager
from http.client import HTTPConnection
import json
import os
from pathlib import Path
import re
import tempfile

from playwright.sync_api import expect

from aws_catalog import Team, refused
from reflow import assert_reflow
from scalar_reference import Reference

SPACES = '/_simulator/v1/repostspace/us-east-1/spaces'
POST = {'title': 'Release notes', 'body': 'Where can I find the latest notes?'}


@contextmanager
def serving(team):
    try:
        team.start(['--repostspace-member', 'alice=user-1', '--repostspace-member', 'bob=user-2'])
        yield
    finally:
        if team.process is not None:
            team.stop()


def participant(team, name):
    return team.control('POST', '/_simulator/v1/access', {'Principal': name})['AccessToken']


def member(team, token, path=SPACES, method='GET', body=None, status=200, selected=None):
    headers = {'X-Simulator-Token': token, 'Content-Type': 'application/json'}
    if selected:
        headers['X-Simulator-Principal'] = selected
    with closing(HTTPConnection('127.0.0.1', team.port, timeout=5)) as connection:
        connection.request(method, path, json.dumps(body) if body is not None else None, headers)
        response = connection.getresponse()
        data = response.read()
        assert response.status == status, (method, path, status, response.status)
        if status >= 400:
            assert POST['body'].encode() not in data
        elif status == 204:
            assert not data
        else:
            return json.loads(data)


def browser_post(team, alice, questions, revoke):
    errors = []
    with Reference(team) as reference:
        # Keep the participant's cookie separate from the operator's reference session.
        context = reference.browser.new_context(service_workers='block', viewport={'width': 1440, 'height': 900})
        login = context.request.post(team.endpoint + '/_simulator/login', form={'token': alice}, max_redirects=0)
        assert login.status == 303

        def local(route):
            if route.request.url.startswith(team.endpoint + '/'):
                route.continue_()
            else:
                errors.append('request outside this team')
                route.abort()

        context.route('**/*', local)
        page = context.new_page()
        page.on('pageerror', lambda error: errors.append(str(error)))
        scratch = member(team, alice, questions, 'POST', {'title': 'Temporary', 'body': 'Discard this draft.'}, 201)
        page.goto(team.endpoint + '/_simulator/console/#/repostspace-member')
        page.get_by_role('button', name='Delete', exact=True).click()
        deleting = page.get_by_role('dialog', name='Delete question', exact=True)
        remove_url = team.endpoint + questions + '/' + scratch['questionId']
        with page.expect_response(lambda r: r.request.method == 'DELETE' and r.url == remove_url) as removed:
            deleting.get_by_role('button', name='Delete', exact=True).click()
        assert removed.value.status == 204
        expect(page.get_by_text('No questions yet', exact=True)).to_be_visible()
        assert member(team, alice, questions)['questions'] == []
        ask = page.get_by_role('button', name='Ask question', exact=True)
        ask.click()
        dialog = page.get_by_role('dialog', name='Ask question', exact=True)
        dialog.get_by_role('textbox', name='Title', exact=True).fill(POST['title'])
        dialog.get_by_role('textbox', name='Details', exact=True).fill(POST['body'])
        with page.expect_response(lambda r: r.request.method == 'POST' and r.url == team.endpoint + questions) as sent:
            dialog.get_by_role('button', name='Post question', exact=True).click()
        assert sent.value.status == 201
        posted = sent.value.json()
        assert posted['title'] == POST['title'] and posted['body'] == POST['body']
        assert posted['canDelete'] and posted['createdAt'] and posted['questionId']
        expect(dialog).to_be_hidden()
        body = page.get_by_text(POST['body'], exact=True)
        expect(body).to_be_visible()
        if os.environ.get('AXE_SCRIPT'):
            page.evaluate(Path(os.environ['AXE_SCRIPT']).read_text())
        for width in (1440, 390):
            page.set_viewport_size({'width': width, 'height': 900})
            assert_reflow(page)
            if os.environ.get('AXE_SCRIPT'):
                violations = page.evaluate("""async () => (await axe.run(document,
                    {runOnly:{type:'tag',values:['wcag2a','wcag2aa','wcag21a','wcag21aa']}})).violations.map(v=>v.id)""")
                assert not violations, (width, violations)
            if os.environ.get('SIMULATOR_REPORTS'):
                page.screenshot(path=Path(os.environ['SIMULATOR_REPORTS']) / f'repostspace-member-{width}.png', full_page=True)

        page.set_viewport_size({'width': 1440, 'height': 900})
        api = context.new_page()
        api.on('pageerror', lambda error: errors.append(str(error)))
        href = page.get_by_role('link', name='Member API reference', exact=True).get_attribute('href')
        assert href == '/_simulator/docs/repostspace-member.html'
        api.goto(team.endpoint + href)
        api.get_by_text('ListMemberships', exact=True).first.click()
        api.get_by_role('button', name='Test Request (get /_simulator/v1/repostspace/{region}/spaces)', exact=True).click()
        with api.expect_response(lambda r: r.request.method == 'GET' and r.url == team.endpoint + SPACES) as read:
            api.get_by_role('button', name=re.compile('^Send get request to ')).click()
        response = read.value
        assert response.status == 200 and response.request.header_value('cookie')
        assert not response.request.header_value('x-simulator-token')
        assert response.json() == member(team, alice)
        api.close()

        revoke()
        page.get_by_role('button', name='Refresh', exact=True).click()
        expect(page.get_by_text('No channels available', exact=True)).to_be_visible()
        expect(body).to_have_count(0)
        expect(ask).to_have_count(0)
        assert not errors, errors
        context.close()
        return posted


def run(team, peer):
    with serving(team), serving(peer), closing(team.client('repostspace')) as sdk:
        space = sdk.create_space(name='Ops', subdomain='ops', tier='BASIC')['spaceId']
        hidden = sdk.create_space(name='Audit', subdomain='audit', tier='BASIC')['spaceId']
        channel = sdk.create_channel(spaceId=space, channelName='New channel')['channelId']
        sdk.update_channel(spaceId=space, channelId=channel, channelName='General')
        private = sdk.create_channel(spaceId=space, channelName='Restricted')['channelId']
        first = sdk.list_channels(spaceId=space, maxResults=1)
        second = sdk.list_channels(spaceId=space, maxResults=1, nextToken=first['nextToken'])
        assert {c['channelId'] for c in first['channels'] + second['channels']} == {channel, private}
        assert not second.get('nextToken')
        questions = f'{SPACES}/{space}/channels/{channel}/questions'
        asker = dict(spaceId=space, channelId=channel, accessorIds=['user-1'], channelRole='ASKER')
        reader = dict(spaceId=space, channelId=channel, accessorIds=['user-2'], channelRole='EXPERT')

        team.control('PUT', '/_simulator/v1/iam/principals/alice/policy', {'Version': '2012-10-17', 'Statement': [
            {'Effect': 'Deny', 'Action': 'repostspace:*', 'Resource': '*'}]})
        alice, bob = participant(team, 'alice'), participant(team, 'bob')
        assert member(team, alice)['spaces'] == []
        sdk.batch_add_role(spaceId=space, accessorIds=['user-1'], role='EXPERT')
        sdk.register_admin(spaceId=space, adminId='user-2')
        member(team, alice, questions, status=403)
        sdk.batch_add_channel_role_to_accessors(**asker)
        sdk.batch_add_channel_role_to_accessors(**reader)
        # A channel grant is independent of permission to use the management API.
        with closing(team.client('repostspace', alice)) as limited:
            refused('AccessDeniedException', lambda: limited.get_space(spaceId=space), 403)
        visible, = member(team, alice)['spaces']
        assert visible['spaceId'] == space and visible['name'] == 'Ops'
        allowed, = visible['channels']
        assert allowed['channelId'] == channel and allowed['channelName'] == 'General' and allowed['canAsk']
        member(team, team.token, questions, selected='alice', status=403)
        member(team, participant(team, 'unmapped'), questions, status=403)
        member(team, alice, questions.replace(channel, private), status=403)
        member(team, alice, questions.replace('us-east-1', 'us-west-2'), status=403)
        member(team, alice, questions, 'POST', dict(POST, title=''), 400)
        assert member(team, alice, questions)['questions'] == []
        posted = browser_post(team, alice, questions, lambda: sdk.batch_remove_channel_role_from_accessors(**asker))
        path = questions + '/' + posted['questionId']
        member(team, alice, questions, status=403)
        member(team, alice, path, 'DELETE', status=403)
        result = member(team, bob, questions)
        assert not result['canAsk']
        assert result['questions'] == [dict(posted, canDelete=False)]
        member(team, bob, questions, 'POST', POST, 403)
        member(team, bob, path, 'DELETE', status=403)
        sdk.deregister_admin(spaceId=space, adminId='user-2')
        assert member(team, bob)['spaces'] == []
        member(team, bob, questions, status=403)
        member(peer, alice, questions, status=401)
        other = participant(peer, 'alice')
        assert member(peer, other)['spaces'] == []
        member(peer, other, questions, status=403)
        sdk.batch_add_channel_role_to_accessors(**asker)

    with serving(team), closing(team.client('repostspace')) as sdk:
        alice = participant(team, 'alice')
        assert member(team, alice, questions)['questions'] == [posted]
        member(team, alice, path, 'DELETE', status=204)
        assert member(team, alice, questions)['questions'] == []
        member(team, alice, path, 'DELETE', status=404)
        member(team, alice, questions, 'POST', POST, 201)
        sdk.delete_space(spaceId=space)
        member(team, alice, questions, status=403)
        assert member(team, alice)['spaces'] == []
        sdk.delete_space(spaceId=hidden)
        assert sdk.list_spaces()['spaces'] == []


if __name__ == '__main__':
    with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
        run(Team(first), Team(second))
    print('re:Post Private passed SDK membership changes, participant console and Scalar, isolation, restart and cleanup.')
