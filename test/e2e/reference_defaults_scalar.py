"""Send operations from the embedded API reference with only the values it fills in.

An unsigned request names its AWS service in X-Simulator-Service, and some
operations share a path and differ in one fixed query value. The reference
fills in both, so the learner types only the members of the operation. This
covers a list operation of a service whose header used to be optional, and the
three ways to create the attendees of a Chime SDK meeting, two of which used to
be missing from the reference. boto3 reads back what the reference created.
CHROMIUM_EXECUTABLE may name the browser binary.
"""
import json
import os
import re
import tempfile
from urllib.parse import parse_qs, urlsplit

from playwright.sync_api import expect, sync_playwright

from aws_catalog import Team


def send(context, team, model, service, operation, method, template, params=None, body=None, query=None, status=200):
    page, sent, errors = context.new_page(), [], []
    page.on('pageerror', lambda error: errors.append(str(error)))
    page.on('request', lambda r: sent.append(r) if not urlsplit(r.url).path.startswith('/_simulator/') else None)
    page.goto(f'{team.endpoint}/_simulator/docs/catalog.html?api={model}')
    page.get_by_text(operation, exact=True).first.click()
    page.get_by_role('button', name=f'Test Request ({method.lower()} {template})', exact=True).click()
    dialog = page.get_by_role('dialog').filter(has=page.get_by_role('button', name='Close Client', exact=True))
    for name, value in (params or {}).items():
        row = dialog.get_by_role('row').filter(has=page.get_by_role('checkbox', name=f'Include {name} in request', exact=True))
        field = row.get_by_role('combobox', name='Value', exact=True)
        field.fill(value)
        field.press('Tab')
        expect(field).to_have_text(value)
    if body is not None:
        block = dialog.get_by_role('region', name='Request: ' + operation, exact=True)
        block.get_by_role('tab', name='Body', exact=True).press('Enter')
        editor = block.locator('.cm-content[contenteditable=true]:visible')
        editor.click()
        editor.press('ControlOrMeta+a')
        page.keyboard.insert_text(json.dumps(body))
        assert json.loads(editor.inner_text()) == body
    path = template.partition('#')[0]
    for name, value in (params or {}).items():
        path = path.replace('{' + name + '}', value)
    assert not sent, 'Scalar sent a request before Send'
    with page.expect_response(lambda r: urlsplit(r.url).path == path and r.request.method == method) as observed:
        dialog.get_by_role('button', name=re.compile(f'^Send {method.lower()} request to ')).click()
    response = observed.value
    assert [r.url for r in sent] == [response.request.url] and not errors, (sent, errors)
    assert response.request.header_value('x-simulator-service') == service
    assert response.request.header_value('authorization') is None
    assert parse_qs(urlsplit(response.request.url).query) == (query or {}), response.request.url
    assert response.status == status, (operation, response.status, response.text())
    out = response.json()
    page.close()
    return out


def main():
    with tempfile.TemporaryDirectory() as directory, sync_playwright() as playwright:
        team = Team(directory)
        team.start()
        try:
            browser = playwright.chromium.launch(chromium_sandbox=True, executable_path=os.environ.get('CHROMIUM_EXECUTABLE'))
            context = browser.new_context(service_workers='block', viewport={'width': 1440, 'height': 960})
            login = context.request.post(team.endpoint + '/_simulator/login', form={'token': team.token}, max_redirects=0)
            assert login.status == 303, login.status

            assert send(context, team, 'eks', 'eks', 'ListClusters', 'GET', '/clusters') == {'clusters': []}

            model, chime = 'chime-sdk-meetings', team.client('chime-sdk-meetings')
            fields = {'ClientRequestToken': 'one', 'MediaRegion': 'us-east-1', 'ExternalMeetingId': 'first'}
            first = send(context, team, model, 'chime', 'CreateMeeting', 'POST', '/meetings', body=fields)['Meeting']['MeetingId']
            assert chime.get_meeting(MeetingId=first)['Meeting']['ExternalMeetingId'] == 'first'
            both = send(context, team, model, 'chime', 'CreateMeetingWithAttendees', 'POST', '/meetings#operation=create-attendees',
                        body={**fields, 'ClientRequestToken': 'two', 'Attendees': [{'ExternalUserId': 'user-a'}]},
                        query={'operation': ['create-attendees']})
            assert [a['ExternalUserId'] for a in both['Attendees']] == ['user-a'], both
            added = send(context, team, model, 'chime', 'BatchCreateAttendee', 'POST', '/meetings/{MeetingId}/attendees#operation=batch-create',
                         params={'MeetingId': first}, body={'Attendees': [{'ExternalUserId': 'user-b'}, {'ExternalUserId': 'user-c'}]},
                         query={'operation': ['batch-create']})
            assert len(added['Attendees']) == 2, added
            single = send(context, team, model, 'chime', 'CreateAttendee', 'POST', '/meetings/{MeetingId}/attendees',
                          params={'MeetingId': first}, body={'ExternalUserId': 'user-d'})
            assert single['Attendee']['ExternalUserId'] == 'user-d', single
            stored = {a['ExternalUserId'] for a in chime.list_attendees(MeetingId=first)['Attendees']}
            assert stored == {'user-b', 'user-c', 'user-d'}, stored
            for meeting in (first, both['Meeting']['MeetingId']):
                chime.delete_meeting(MeetingId=meeting)
            browser.close()
        finally:
            team.stop()
    print('The reference sent five unsigned requests with its own header and query values; boto3 read the result back')


if __name__ == '__main__':
    main()
