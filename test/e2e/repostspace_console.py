"""Grant and revoke re:Post Private roles in the console and read them back with the SDK and a Scalar Send.

The space and the channel panels are driven at 1440 and 390 pixels. A learner
whose policy denies the grant sees the refusal and the unchanged roles.
Screenshots go to SIMULATOR_REPORTS/repostspace when it is set.
"""
import os
from pathlib import Path
import re
import tempfile

from playwright.sync_api import expect

from aws_catalog import Team
from scalar_reference import Reference

SHOTS = os.environ.get('SIMULATOR_REPORTS') and Path(os.environ['SIMULATOR_REPORTS'], 'repostspace')


def shot(page, name):
    if SHOTS:
        SHOTS.mkdir(parents=True, exist_ok=True)
        page.screenshot(path=SHOTS / (name + '.png'), full_page=True)


def open_record(browser, team, token, width, tab, record):
    """The detail page of one space or channel for the identity that owns the token."""
    context = browser.new_context(service_workers='block', viewport={'width': width, 'height': 960 if width > 600 else 844}, device_scale_factor=2)
    context.errors = []
    login = context.request.post(team.endpoint + '/_simulator/login', form={'token': token}, max_redirects=0)
    assert login.status == 303, login.status
    page = context.new_page()
    page.on('pageerror', lambda error: context.errors.append(str(error)))
    page.goto(team.endpoint + '/_simulator/console/#/catalog')
    page.get_by_role('button', name=re.compile('^Catalog service')).click()
    page.get_by_role('option', name=re.compile('^AWS re:Post Private')).first.click()
    page.get_by_role('tab', name=tab, exact=True).click()
    page.get_by_role('link', name=record, exact=True).click()
    expect(page.get_by_role('heading', name='Roles', exact=True)).to_be_visible()
    return page


def change(page, accessor, role, action):
    page.get_by_label('Accessor ID', exact=True).fill(accessor)
    page.get_by_role('button', name=re.compile('^Role ')).click()
    page.get_by_role('option', name=re.compile(f'(^|^Selected ){role}$')).click()  # the chosen option says so in its name
    page.get_by_role('button', name=action, exact=True).click()


def close(page):
    assert not page.context.errors, page.context.errors
    # A narrow page scrolls down, never sideways.
    assert page.evaluate('document.documentElement.scrollWidth <= document.documentElement.clientWidth')
    page.context.close()


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-repost-console-') as directory:
        team = Team(directory)
        team.start()
        try:
            sdk = team.client('repostspace')
            space = sdk.create_space(name='ops', subdomain='ops', tier='BASIC')['spaceId']
            channel = sdk.create_channel(spaceId=space, channelName='general')['channelId']
            closed = sdk.create_channel(spaceId=space, channelName='restricted')['channelId']
            held = lambda of=channel: sdk.get_channel(spaceId=space, channelId=of).get('channelRoles', {})
            sdk.batch_add_channel_role_to_accessors(spaceId=space, channelId=closed, accessorIds=['group-1'], channelRole='EXPERT')
            arn = f'arn:aws:repostspace:us-east-1:000000000000:space/{space}'
            team.control('PUT', '/_simulator/v1/iam/principals/moderator/policy', {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': 'repostspace:*', 'Resource': '*'},
                {'Effect': 'Deny', 'Action': 'repostspace:BatchAddChannelRoleToAccessors', 'Resource': arn}]})
            learner = team.control('POST', '/_simulator/v1/access', {'Principal': 'moderator'})['AccessToken']
            with Reference(team) as reference:
                browser = reference.browser
                for width in (1440, 390):
                    page = open_record(browser, team, team.token, width, 'Channels', 'general')
                    expect(page.get_by_text('No roles are granted.')).to_be_visible()
                    # A channel has no administrators; its roles are not those of a space.
                    expect(page.get_by_role('heading', name='Administrators')).to_have_count(0)
                    shot(page, f'channel-empty-{width}')
                    change(page, 'user-1', 'ASKER', 'Grant role')
                    expect(page.get_by_role('row', name='user-1 ASKER', exact=True)).to_be_visible()
                    change(page, 'user-1', 'MODERATOR', 'Grant role')
                    expect(page.get_by_role('row', name='user-1 ASKER, MODERATOR', exact=True)).to_be_visible()
                    assert held() == {'user-1': ['ASKER', 'MODERATOR']}, held()
                    shot(page, f'channel-roles-{width}')
                    sent = reference.rest('repostspace', 'GetChannel', 'GET', '/spaces/{spaceId}/channels/{channelId}', {'spaceId': space, 'channelId': channel})
                    assert sent['channelRoles'] == held(), sent
                    for role in ('ASKER', 'MODERATOR'):
                        change(page, 'user-1', role, 'Revoke role')
                    expect(page.get_by_text('No roles are granted.')).to_be_visible()
                    assert held() == {}
                    close(page)

                    page = open_record(browser, team, learner, width, 'Channels', 'restricted')
                    change(page, 'user-9', 'ASKER', 'Grant role')
                    expect(page.get_by_text(re.compile('403:.*explicitDeny'))).to_be_visible()
                    expect(page.get_by_role('row', name='group-1 EXPERT', exact=True)).to_be_visible()
                    assert held(closed) == {'group-1': ['EXPERT']}, held(closed)
                    shot(page, f'channel-denied-{width}')
                    close(page)

                    page = open_record(browser, team, team.token, width, 'Spaces', 'ops')
                    page.get_by_label('Administrator ID', exact=True).fill('admin-1')
                    page.get_by_role('button', name='Register administrator', exact=True).click()
                    page.get_by_role('button', name='Deregister admin-1', exact=True).wait_for()
                    change(page, 'user-1', 'ADMINISTRATOR', 'Grant role')
                    expect(page.get_by_role('row', name='user-1 ADMINISTRATOR', exact=True)).to_be_visible()
                    record = sdk.get_space(spaceId=space)
                    assert record['userAdmins'] == ['admin-1'] and record['roles'] == {'user-1': ['ADMINISTRATOR']}, record
                    shot(page, f'space-access-{width}')
                    page.get_by_role('button', name='Deregister admin-1', exact=True).click()
                    expect(page.get_by_text('No administrators are registered.')).to_be_visible()
                    change(page, 'user-1', 'ADMINISTRATOR', 'Revoke role')
                    expect(page.get_by_text('No roles are granted.')).to_be_visible()
                    record = sdk.get_space(spaceId=space)
                    assert 'userAdmins' not in record and 'roles' not in record, record
                    close(page)
            team.stop()
            team.start()
            sdk = team.client('repostspace')
            with Reference(team) as reference:
                page = open_record(reference.browser, team, team.token, 1440, 'Channels', 'restricted')
                expect(page.get_by_role('row', name='group-1 EXPERT', exact=True)).to_be_visible()
                # Nothing else on the page still shows a role that the panel has taken away.
                change(page, 'group-1', 'EXPERT', 'Revoke role')
                expect(page.get_by_text('No roles are granted.')).to_be_visible()
                expect(page.get_by_text('group-1')).to_have_count(0)
                close(page)
            sdk.delete_space(spaceId=space)
            assert sdk.list_spaces()['spaces'] == []
        finally:
            team.stop()
    print('re:Post Private channel and space roles in the console matched the SDK, the reference, a restart and a denied space.')


if __name__ == '__main__':
    main()
