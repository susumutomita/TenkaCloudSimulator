"""Drive the AWS Health events workflow through boto3 and the real console, across a restart.

Run by hand against dist/tenkacloud-simulator (no CI step runs it). Events are
operator-supplied synthetic fixture data, not AWS events.
"""
import os
import re
import tempfile
from urllib.parse import urlsplit

from botocore.exceptions import ClientError
from playwright.sync_api import expect, sync_playwright
from aws_catalog import Team
from health_events import FOREIGN, OPEN, UPCOMING, events_flags


def choose(page, label, option):
    page.get_by_role('button', name=re.compile('^' + re.escape(label))).click()
    page.get_by_role('option', name=re.compile('^' + re.escape(option))).click()


def check_sdk(sdk):
    events = sdk.describe_events()['events']
    assert [e['arn'] for e in events] == [OPEN, UPCOMING], events
    assert [e['statusCode'] for e in events] == ['open', 'upcoming'], events
    paged = sdk.get_paginator('describe_events').paginate(PaginationConfig={'PageSize': 10})
    assert [e['arn'] for page in paged for e in page['events']] == [OPEN, UPCOMING]
    details = sdk.describe_event_details(eventArns=[OPEN, FOREIGN])
    assert [d['event']['arn'] for d in details['successfulSet']] == [OPEN]
    assert [f['eventArn'] for f in details['failedSet']] == [FOREIGN]
    entities = sdk.describe_affected_entities(filter={'eventArns': [OPEN, FOREIGN]})['entities']
    assert [e['entityValue'] for e in entities] == ['i-0fixture00000001'], entities
    try:
        sdk.describe_events_for_organization()
        raise AssertionError('the organizational view must not be served')
    except ClientError as error:
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == 501, error.response


def main():
    with tempfile.TemporaryDirectory() as directory, events_flags() as flags, sync_playwright() as pw:
        team = Team(directory)
        team.start(flags)
        try:
            check_sdk(team.client('health'))
            # A request signed for a Region other than the endpoint's is refused.
            try:
                team.client('health', region='ap-northeast-1').describe_events()
                raise AssertionError('a request signed for ap-northeast-1 was served')
            except ClientError as error:
                assert error.response['Error']['Code'] == 'ValidationException', error.response
            with pw.chromium.launch(chromium_sandbox=os.environ.get('CHROMIUM_NO_SANDBOX') != '1', executable_path=os.environ.get('CHROMIUM_EXECUTABLE')) as browser:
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
                choose(page, 'Catalog service', 'AWS Health ')
                expect(page.get_by_text('AWS_EC2_OPERATIONAL_ISSUE', exact=True)).to_be_visible()
                expect(page.get_by_text('AWS_RDS_MAINTENANCE_SCHEDULED', exact=True)).to_be_visible()
                expect(page.get_by_text('Events (2)')).to_be_visible()
                assert page.get_by_text('AWS_EC2_OPERATIONAL_ISSUE_FOREIGN').count() == 0
                page.get_by_role('row').filter(has_text='AWS_EC2_OPERATIONAL_ISSUE').get_by_role('radio').check()
                expect(page.get_by_text('Synthetic fixture issue')).to_be_visible()
                expect(page.get_by_text('i-0fixture00000001', exact=True)).to_be_visible()
                assert page.get_by_text('i-0fixture00000002').count() == 0
                # Selecting another event replaces the details and entities.
                page.get_by_role('row').filter(has_text='AWS_RDS_MAINTENANCE_SCHEDULED').get_by_role('radio').check()
                expect(page.get_by_text('Synthetic fixture maintenance')).to_be_visible()
                expect(page.get_by_text('fixture-db', exact=True)).to_be_visible()
                assert page.get_by_text('i-0fixture00000001', exact=True).count() == 0
                page.set_viewport_size({'width': 390, 'height': 844})
                assert page.locator('html').evaluate('el=>el.scrollWidth<=window.innerWidth+1')
                assert not errors and not outside, (errors, outside)
            team.stop()
            team.start(flags)
            check_sdk(team.client('health'))
            team.stop()
            # Without the file a restarted process has no events.
            team.start()
            assert team.client('health').describe_events()['events'] == []
        finally:
            if team.process is not None:
                team.stop()
    print('AWS Health workflow passed')


if __name__ == '__main__':
    main()
