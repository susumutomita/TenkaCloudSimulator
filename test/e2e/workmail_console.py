"""WorkMail users through stock boto3, the Cloudscape console and Scalar.

Run by hand against dist/tenkacloud-simulator with CHROMIUM_EXECUTABLE set
(it is not a CI step). boto3 creates an organization and two users; the
console's WorkMail users panel lists them, enables a mailbox (first on a
foreign domain, which is refused), sets its quota and disables it, at
1440x960 and 390x844; boto3 and a Scalar Send of ListUsers read the same state.
"""
import json
import os
from pathlib import Path
import re
from tempfile import TemporaryDirectory
from urllib.parse import urlsplit

from playwright.sync_api import expect, sync_playwright

from aws_catalog import Team

TITLE = 'Amazon WorkMail'
REPORTS = Path(os.environ.get('E2E_REPORTS', 'reports/e2e')).resolve()


def console(context, team):
    assert context.request.post(team.endpoint + '/_simulator/login', form={'token': team.token}, max_redirects=0).status == 303
    page = context.new_page()
    page.goto(team.endpoint + '/_simulator/console/')
    page.get_by_role('button', name='Services', exact=True).click()
    page.get_by_role('menuitem', name='Service catalog', exact=True).click()
    page.get_by_role('button', name=re.compile('^Catalog service')).click()
    page.get_by_role('option', name=re.compile('^' + TITLE)).click()
    return page


def check_panel(context, team, sdk, org, size):
    page = console(context, team)
    page.set_viewport_size(size)
    expect(page.get_by_role('heading', name='WorkMail users', exact=True)).to_be_visible()
    field = page.get_by_label('Organization ID', exact=True)
    field.fill('m-123')
    expect(page.get_by_text('Use an m- identifier of 32 hexadecimal characters.', exact=True)).to_be_visible()
    field.fill(org)
    page.get_by_role('button', name='List users', exact=True).click()
    expect(page.get_by_text('(2)', exact=True)).to_be_visible()
    # Enable carol's mailbox: a foreign domain is refused and shown with the service's message.
    page.get_by_role('row').filter(has_text='carol').get_by_role('radio').check()
    address = page.get_by_label('Email address', exact=True)
    address.fill('carol@example.com')
    page.get_by_role('button', name='Enable mailbox', exact=True).click()
    expect(page.get_by_text(re.compile('^400: The mail domain example.com is not a domain'))).to_be_visible()
    assert sdk.describe_user(OrganizationId=org, UserId='carol')['State'] == 'DISABLED'
    address.fill('carol@console.awsapps.com')
    page.get_by_role('button', name='Enable mailbox', exact=True).click()
    expect(page.get_by_text('Mailbox enabled', exact=True)).to_be_visible()
    # The quota survives a disable and enable, so the first run's value is shown again in the second.
    expect(page.get_by_text(str(sdk.get_mailbox_details(OrganizationId=org, UserId='carol')['MailboxQuota']), exact=True)).to_be_visible()
    assert sdk.describe_user(OrganizationId=org, UserId='carol')['Email'] == 'carol@console.awsapps.com'
    quota = str(size['width'] * 2)
    page.get_by_label('New quota (MB)', exact=True).fill(quota)
    page.get_by_role('button', name='Set quota', exact=True).click()
    expect(page.get_by_text(quota, exact=True)).to_be_visible()
    assert sdk.get_mailbox_details(OrganizationId=org, UserId='carol')['MailboxQuota'] == int(quota)
    width = page.evaluate('[document.documentElement.scrollWidth, window.innerWidth]')
    assert width[0] <= width[1], width
    page.screenshot(path=str(REPORTS / f"workmail-users-{size['width']}x{size['height']}.png"), full_page=True)
    page.get_by_role('button', name='Disable mailbox', exact=True).click()
    expect(page.get_by_text('Mailbox disabled', exact=True)).to_be_visible()
    assert sdk.describe_user(OrganizationId=org, UserId='carol')['State'] == 'DISABLED'
    page.close()


def check_scalar(context, team, sdk, org):
    page = context.new_page()
    target = 'WorkMailService.ListUsers'
    spec_url = team.endpoint + '/_simulator/docs/catalog/workmail.json'
    with page.expect_response(lambda r: r.url == spec_url) as loaded:
        page.goto(team.endpoint + '/_simulator/docs/catalog.html?api=workmail')
    operation = loaded.value.json()['paths']['/']['post']
    page.get_by_role('link', name='post /', exact=True).click()
    page.get_by_test_id('example-picker').click()
    page.get_by_role('option', name='X-Amz-Target: ' + target, exact=True).click()
    page.get_by_role('button', name='Test Request (post /)', exact=True).click()
    dialog = page.get_by_role('dialog').filter(has=page.get_by_role('button', name='Close Client', exact=True))
    request = dialog.get_by_role('region', name='Request: ' + operation['summary'], exact=True)
    request.get_by_role('tab', name='Headers', exact=True).press('Enter')
    row = request.get_by_role('row', name=re.compile('^Include X-Amz-Target in request'))
    row.get_by_role('button', name=re.compile('^WorkMailService')).click()
    page.get_by_role('menuitem', name=target, exact=True).click()
    expect(row.get_by_role('checkbox')).to_be_checked()
    request.get_by_role('tab', name='Body', exact=True).press('Enter')
    editor = request.locator('.cm-content[contenteditable=true]:visible')
    editor.click()
    editor.press('ControlOrMeta+a')
    payload = {'OrganizationId': org}
    page.keyboard.insert_text(json.dumps(payload))
    with page.expect_response(lambda r: r.url == team.endpoint + '/' and r.request.method == 'POST') as sent:
        dialog.get_by_role('button', name=re.compile('^Send post request to ')).click()
    response = sent.value
    assert response.status == 200 and response.request.post_data_json == payload, response.text()
    assert response.request.header_value('x-amz-target') == target and response.request.header_value('cookie')
    listed = sorted((user['Name'], user['State']) for user in response.json()['Users'])
    expected = sorted((user['Name'], user['State']) for user in sdk.list_users(OrganizationId=org)['Users'])
    assert listed == expected == [('bob', 'DISABLED'), ('carol', 'DISABLED')], (listed, expected)
    page.screenshot(path=str(REPORTS / 'workmail-scalar-list-users.png'))
    page.close()


def main():
    REPORTS.mkdir(parents=True, exist_ok=True)
    executable = Path(os.environ['CHROMIUM_EXECUTABLE']).resolve(strict=True)
    with TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            sdk = team.client('workmail')
            org = sdk.create_organization(Alias='console')['OrganizationId']
            for name in ('bob', 'carol'):
                sdk.create_user(OrganizationId=org, Name=name, DisplayName=name.title())
            with sync_playwright() as playwright:
                with playwright.chromium.launch(executable_path=str(executable), args=['--proxy-server=http://127.0.0.1:9', '--proxy-bypass-list=127.0.0.1',
                                                '--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1']) as browser:
                    with browser.new_context(service_workers='block') as context:
                        for size in ({'width': 1440, 'height': 960}, {'width': 390, 'height': 844}):
                            check_panel(context, team, sdk, org, size)
                        check_scalar(context, team, sdk, org)
            for name in ('bob', 'carol'):
                sdk.delete_user(OrganizationId=org, UserId=name)
            sdk.delete_organization(OrganizationId=org, DeleteDirectory=True)
            assert sdk.list_organizations()['OrganizationSummaries'] == []
        finally:
            team.stop()
    print('workmail users console and Scalar passed')


if __name__ == '__main__':
    main()
