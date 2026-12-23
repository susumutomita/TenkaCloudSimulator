"""Drive Amazon Chime SDK meetings and messaging channels against the built binary.

Creates a meeting with attendees and a channel with memberships through boto3,
restarts the process, reads everything back, then checks that the Cloudscape
panels list the same attendees and channel members. No AWS account or network.
"""
import os
from pathlib import Path
import re
import tempfile
from urllib.parse import urlsplit

from botocore.exceptions import ClientError
from playwright.sync_api import expect, sync_playwright
from aws_catalog import Team
from scalar_reference import Reference


def refused(code, call, **kwargs):
    try:
        call(**kwargs)
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response['Error']
        return
    raise AssertionError(f'{call.__name__} was not refused with {code}')


def attendees(meetings, mid, size):
    found, token, pages = [], None, 0
    while True:
        args = {'MeetingId': mid, 'MaxResults': size, **({'NextToken': token} if token else {})}
        page = meetings.list_attendees(**args)
        found += page['Attendees']
        pages += 1
        token = page.get('NextToken')
        if not token:
            return found, pages


def choose(page, label, option):
    page.get_by_role('button', name=re.compile('^' + re.escape(label))).click()
    page.get_by_role('option', name=re.compile('^' + re.escape(option))).click()


def main():
    with tempfile.TemporaryDirectory() as directory, sync_playwright() as pw:
        team = Team(directory)
        team.start()
        try:
            meetings, identity, messaging = (team.client(n) for n in ('chime-sdk-meetings', 'chime-sdk-identity', 'chime-sdk-messaging'))
            meeting = meetings.create_meeting(ClientRequestToken='e2e-meeting', MediaRegion='us-east-1', ExternalMeetingId='e2e standup')['Meeting']
            assert 'MediaPlacement' not in meeting
            mid = meeting['MeetingId']
            alice = meetings.create_attendee(MeetingId=mid, ExternalUserId='alice')['Attendee']
            batch = meetings.batch_create_attendee(MeetingId=mid, Attendees=[{'ExternalUserId': f'guest-{i:03d}'} for i in range(100)])
            assert len(batch['Attendees']) == 100 and not batch['Errors']
            assert meetings.create_attendee(MeetingId=mid, ExternalUserId='ALICE')['Attendee']['AttendeeId'] == alice['AttendeeId']
            refused('BadRequestException', meetings.create_meeting, ClientRequestToken='e2e-x', MediaRegion='us-east-1', ExternalMeetingId='xx',
                    NotificationsConfiguration={'SnsTopicArn': 'arn:aws:sns:us-east-1:000000000000:t'})

            app = identity.create_app_instance(Name='e2e-app', ClientRequestToken='e2e-app')['AppInstanceArn']
            users = {name: identity.create_app_instance_user(AppInstanceArn=app, AppInstanceUserId=name, Name=name.title(), ClientRequestToken='e2e-' + name)['AppInstanceUserArn']
                     for name in ('mod', 'member', 'guest')}
            channel = messaging.create_channel(AppInstanceArn=app, Name='e2e room', Mode='RESTRICTED', ClientRequestToken='e2e-room',
                                               MemberArns=[users['member']], ChimeBearer=users['mod'])['ChannelArn']
            refused('ForbiddenException', messaging.create_channel_membership, ChannelArn=channel, MemberArn=users['guest'], Type='DEFAULT', ChimeBearer=users['member'])
            messaging.create_channel_membership(ChannelArn=channel, MemberArn=users['guest'], Type='DEFAULT', ChimeBearer=users['mod'])

            team.stop()
            team.start()
            meetings, identity, messaging = (team.client(n) for n in ('chime-sdk-meetings', 'chime-sdk-identity', 'chime-sdk-messaging'))
            assert meetings.get_attendee(MeetingId=mid, AttendeeId=alice['AttendeeId'])['Attendee']['JoinToken'] == alice['JoinToken']
            assert attendees(meetings, mid, 30) == (attendees(meetings, mid, 100)[0], 4) and len(attendees(meetings, mid, 30)[0]) == 101
            members = messaging.list_channel_memberships(ChannelArn=channel, ChimeBearer=users['guest'])['ChannelMemberships']
            assert sorted(m['Member']['Name'] for m in members) == ['Guest', 'Member']

            with Reference(team, pw) as reference:
                [seen] = reference.rest('chime-sdk-messaging', 'ListChannels', 'GET', '/channels', {'app-instance-arn': app},
                                        headers={'x-amz-chime-bearer': users['mod']})['Channels']
                assert (seen['ChannelArn'], seen['Name']) == (channel, 'e2e room'), seen

            with pw.chromium.launch(chromium_sandbox=True, executable_path=os.environ.get('CHROMIUM_EXECUTABLE')) as browser:
                ctx = browser.new_context(service_workers='block', viewport={'width': 1440, 'height': 960})
                outside, errors = [], []

                def guard(route):
                    parts = urlsplit(route.request.url)
                    if parts.scheme == 'http' and parts.netloc == urlsplit(team.endpoint).netloc:
                        route.continue_()
                    else:
                        outside.append(parts.hostname)
                        route.abort()
                ctx.route('**/*', guard)
                assert ctx.request.post(team.endpoint + '/_simulator/login', form={'token': team.token}, max_redirects=0).status == 303
                page = ctx.new_page()
                page.on('pageerror', lambda error: errors.append(str(error)))
                page.goto(team.endpoint + '/_simulator/console/#/catalog')
                choose(page, 'Catalog service', 'Amazon Chime SDK Meetings')
                page.get_by_label('Meeting ID', exact=True).fill(mid)
                page.get_by_role('button', name='Open meeting', exact=True).click()
                expect(page.get_by_text('(101)', exact=True)).to_be_visible()
                page.get_by_label('External user ID', exact=True).fill('from-console')
                page.get_by_role('button', name='Add attendee', exact=True).click()
                expect(page.get_by_text('(102)', exact=True)).to_be_visible()
                assert any(a['ExternalUserId'] == 'from-console' for a in attendees(meetings, mid, 100)[0])
                choose(page, 'Catalog service', 'Amazon Chime SDK Messaging')
                page.get_by_label('App instance ARN', exact=True).fill(app)
                page.get_by_label('Bearer AppInstanceUser ARN', exact=True).fill(users['mod'])
                page.get_by_role('button', name='Load channels', exact=True).click()
                page.get_by_role('row', name=re.compile('e2e room')).get_by_role('radio').check()
                expect(page.get_by_text('Guest', exact=True)).to_be_visible()
                expect(page.get_by_text('Member', exact=True)).to_be_visible()
                page.set_viewport_size({'width': 390, 'height': 844})
                assert page.locator('html').evaluate('el=>el.scrollWidth<=window.innerWidth+1')
                assert not outside and not errors, (outside, errors)
                ctx.close()

            messaging.delete_channel(ChannelArn=channel, ChimeBearer=users['mod'])
            identity.delete_app_instance(AppInstanceArn=app)
            meetings.delete_meeting(MeetingId=mid)
            refused('NotFoundException', meetings.get_meeting, MeetingId=mid)
            refused('BadRequestException', identity.list_app_instance_users, AppInstanceArn=app)
        finally:
            team.stop()
    print('Chime SDK meeting, attendees, channel and memberships survived a restart and matched the console; cleanup passed.')


if __name__ == '__main__':
    main()
