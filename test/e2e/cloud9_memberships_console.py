"""Check Cloudscape membership writes and a Scalar Send against the same SDK state."""
from contextlib import ExitStack
import json
import re
from urllib.parse import urlsplit

from playwright.sync_api import expect

from cloud9_session_fixture import cleanup_cloud9_role, issue_cloud9_identities


def scalar_members(context, team, environment, identities):
    with context.new_page() as page:
        target = 'AWSCloud9WorkspaceManagementService.DescribeEnvironmentMemberships'
        spec_url = team.endpoint + '/_simulator/docs/catalog/cloud9.json'
        with page.expect_response(lambda r: r.url == spec_url) as loaded:
            page.goto(team.endpoint + '/_simulator/docs/catalog.html?api=cloud9')
        operation = loaded.value.json()['paths']['/']['post']
        page.get_by_role('link', name='post /', exact=True).click()
        page.get_by_test_id('example-picker').click()
        page.get_by_role('option', name='X-Amz-Target: ' + target, exact=True).click()
        page.get_by_role('button', name='Test Request (post /)', exact=True).click()
        dialog = page.get_by_role('dialog').filter(has=page.get_by_role('button', name='Close Client', exact=True))
        request = dialog.get_by_role('region', name='Request: ' + operation['summary'], exact=True)
        request.get_by_role('tab', name='Headers', exact=True).press('Enter')
        row = request.get_by_role('row', name=re.compile('^Include X-Amz-Target in request'))
        row.get_by_role('button', name=re.compile('^AWSCloud9WorkspaceManagementService')).click()
        page.get_by_role('menuitem', name=target, exact=True).click()
        expect(row.get_by_role('checkbox')).to_be_checked()
        request.get_by_role('tab', name='Body', exact=True).press('Enter')
        editor = request.locator('.cm-content[contenteditable=true]:visible')
        editor.click()
        editor.press('ControlOrMeta+a')
        payload = {'environmentId': environment, 'userArn': identities['collaboratorArn']}
        page.keyboard.insert_text(json.dumps(payload))
        with page.expect_response(lambda r: r.url == team.endpoint+'/' and r.request.method == 'POST') as sent:
            dialog.get_by_role('button', name=re.compile('^Send post request to ')).click()
        response = sent.value
        assert response.status == 200 and response.request.post_data_json == payload
        assert response.request.header_value('x-amz-target') == target and response.request.header_value('cookie')
        assert response.request.redirected_from is None
        (member,) = response.json()['memberships']
        assert member['userId'] == identities['collaboratorID'] and member['permissions'] == 'read-write'


def check_cloud9_memberships(browser, team):
    sdk = team.client('cloud9')
    with ExitStack() as clean:
        clean.callback(sdk.close)
        identities = issue_cloud9_identities(team)
        clean.callback(cleanup_cloud9_role, team)
        env = sdk.create_environment_ec2(name='browser-sharing', imageId='amazonlinux-2023-x86_64',
                                         instanceType='t3.small', ownerArn=identities['ownerArn'])['environmentId']
        clean.callback(sdk.delete_environment, environmentId=env)
        context = clean.enter_context(browser.new_context(service_workers='block'))
        origin = urlsplit(team.endpoint)
        context.route('**/*', lambda route: route.continue_() if urlsplit(route.request.url)[:2] == origin[:2] else route.abort())
        assert context.request.post(team.endpoint+'/_simulator/login', form={'token':team.token}, max_redirects=0).status == 303
        page = context.new_page()
        page.goto(team.endpoint + '/_simulator/console/')
        page.get_by_role('button', name='Services', exact=True).click()
        page.get_by_role('menuitem', name='Service catalog', exact=True).click()
        page.get_by_role('button', name=re.compile('^Catalog service')).click()
        page.get_by_role('option', name=re.compile('^AWS Cloud9')).click()
        page.get_by_role('link', name=env, exact=True).click()
        page.get_by_label('Local STS session ARN', exact=True).fill(identities['collaboratorArn'])
        page.get_by_role('button', name='Add member', exact=True).click()
        member = page.get_by_role('row').filter(has_text=identities['collaboratorID'])
        expect(member).to_contain_text('read-only')
        member.get_by_role('button', name='Allow writes', exact=True).click()
        expect(member).to_contain_text('read-write')
        result = sdk.describe_environment_memberships(environmentId=env,userArn=identities['collaboratorArn'])
        assert result['memberships'] == [{'environmentId':env,'permissions':'read-write','userArn':identities['collaboratorArn'],'userId':identities['collaboratorID']}]
        scalar_members(context, team, env, identities)
        member.get_by_role('button', name='Remove', exact=True).click()
        member.get_by_role('button', name='Confirm removal', exact=True).click()
        expect(member).to_have_count(0)
        page.get_by_label('Show shared members only', exact=True).uncheck()
        expect(page.get_by_role('row').filter(has_text=identities['ownerID'])).to_contain_text('owner')
        assert len(sdk.describe_environment_memberships(environmentId=env)['memberships']) == 1


if __name__ == '__main__':
    import os
    from pathlib import Path
    from tempfile import TemporaryDirectory

    from playwright.sync_api import sync_playwright
    from aws_catalog import Team

    executable = Path(os.environ['CHROMIUM_EXECUTABLE']).resolve(strict=True)
    with TemporaryDirectory(prefix='cloud9-browser-') as directory, sync_playwright() as playwright:
        team = Team(directory)
        team.start()
        try:
            with playwright.chromium.launch(
                    executable_path=str(executable), chromium_sandbox=True,
                    args=['--proxy-server=http://127.0.0.1:9', '--proxy-bypass-list=127.0.0.1',
                          '--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1']) as browser:
                check_cloud9_memberships(browser, team)
        finally:
            team.stop()
    print('Cloud9 issued local identities, Cloudscape membership changes, SDK readback and Scalar Send passed')
