"""Drive WorkSpaces Thin Client environments with boto3 and the console panel
against dist/tenkacloud-simulator: activation codes, client-token retries of
create and delete, refusals that change nothing, a participant identity
policy, a Region without an endpoint, a restart, and the console list and
delete. Run by hand; no CI step runs it.
"""
import os
import re
import tempfile
from urllib.parse import urlsplit

from botocore.config import Config
from playwright.sync_api import expect, sync_playwright
from aws_catalog import Team, refused

DESKTOP = 'arn:aws:workspaces:us-east-1:000000000000:directory/d-1234567890'
CODE = re.compile(r'^[a-z]{2}[a-z0-9]{6}$')
# The official api. host prefix cannot address the loopback endpoint.
NO_PREFIX = Config(inject_host_prefix=False)


def main():
    with tempfile.TemporaryDirectory() as directory, sync_playwright() as pw:
        team = Team(directory)
        team.start()
        try:
            sdk = team.client('workspaces-thin-client', config=NO_PREFIX)
            first = sdk.create_environment(name='Front desk', desktopArn=DESKTOP, clientToken='front')['environment']
            assert CODE.match(first['activationCode']), first
            assert sdk.create_environment(name='Front desk', desktopArn=DESKTOP, clientToken='front')['environment']['id'] == first['id']
            refused('ConflictException', lambda: sdk.create_environment(name='Other', desktopArn=DESKTOP, clientToken='front'), 409)
            second = sdk.create_environment(name='Back office', desktopArn='arn:aws:appstream:us-east-1:000000000000:stack/kiosk')['environment']
            assert second['activationCode'] != first['activationCode'] and second['desktopType'] == 'appstream'

            # Refusals change nothing.
            before = sdk.list_environments()['environments']
            refused('ValidationException', lambda: sdk.create_environment(name='bad|name', desktopArn=DESKTOP), 400)
            refused('ValidationException', lambda: sdk.create_environment(desktopArn=DESKTOP, deviceCreationTags={'aws:team': 'a'}), 400)
            refused('ResourceNotFoundException', lambda: sdk.update_environment(id=first['id'], desiredSoftwareSetId='12'), 404)
            assert sdk.list_environments()['environments'] == before

            # Every page is read with the token of the page before.
            pages = [page['environments'] for page in sdk.get_paginator('list_environments').paginate(PaginationConfig={'PageSize': 1})]
            assert [len(page) for page in pages] == [1, 1] and {e['id'] for page in pages for e in page} == {first['id'], second['id']}

            updated = sdk.update_environment(id=first['id'], name='Lobby', softwareSetUpdateSchedule='APPLY_IMMEDIATELY')['environment']
            assert updated['name'] == 'Lobby' and updated['activationCode'] == first['activationCode']
            got = sdk.get_environment(id=first['id'])['environment']
            assert got['registeredDevicesCount'] == 0 and got['softwareSetComplianceStatus'] == 'NO_REGISTERED_DEVICES'

            # Only the operator registers a device, and software sets are not implemented.
            assert sdk.list_devices()['devices'] == []
            refused('UnknownOperationException', lambda: sdk.list_software_sets(), 501)

            # The simulator's Region without a Thin Client endpoint refuses the service.
            refused('ValidationException', lambda: team.client('workspaces-thin-client', region='ap-northeast-1', config=NO_PREFIX).list_environments(), 400)

            # A participant identity policy is evaluated before any change.
            team.control('PUT', '/_simulator/v1/iam/principals/thinclient-reader/policy', {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': ['thinclient:List*', 'thinclient:Get*'], 'Resource': '*'},
                {'Effect': 'Deny', 'Action': 'thinclient:DeleteEnvironment', 'Resource': '*'}]})
            reader = team.client('workspaces-thin-client', config=NO_PREFIX,
                                 token=team.control('POST', '/_simulator/v1/access', {'Principal': 'thinclient-reader'})['AccessToken'])
            assert reader.get_environment(id=first['id'])['environment']['name'] == 'Lobby'
            refused('AccessDeniedException', lambda: reader.create_environment(desktopArn=DESKTOP), 403)
            refused('AccessDeniedException', lambda: reader.update_environment(id=first['id'], name='Denied'), 403)
            refused('AccessDeniedException', lambda: reader.delete_environment(id=first['id']), 403)
            assert sdk.get_environment(id=first['id'])['environment']['name'] == 'Lobby'

            # State and activation codes survive a restart.
            team.stop()
            team.start()
            sdk = team.client('workspaces-thin-client', config=NO_PREFIX)
            assert sdk.get_environment(id=first['id'])['environment']['activationCode'] == first['activationCode']

            # A delete retried with its client token succeeds again.
            sdk.delete_environment(id=second['id'], clientToken='drop-second')
            sdk.delete_environment(id=second['id'], clientToken='drop-second')
            refused('ResourceNotFoundException', lambda: sdk.get_environment(id=second['id']), 404)

            # The console panel lists the same environment and deletes it.
            with pw.chromium.launch(chromium_sandbox=os.environ.get('CHROMIUM_NO_SANDBOX') != '1', executable_path=os.environ.get('CHROMIUM_EXECUTABLE')) as browser:
                for viewport in ({'width': 1440, 'height': 960}, {'width': 390, 'height': 844}):
                    ctx = browser.new_context(service_workers='block', viewport=viewport)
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
                    page.get_by_role('button', name=re.compile('^Catalog service')).click()
                    page.get_by_role('option', name=re.compile('^Amazon WorkSpaces Thin Client')).click()
                    page.get_by_role('button', name='Load environments', exact=True).click()
                    # The generic catalog table lists the same environment; read the panel's own table.
                    panel = page.locator('div').filter(has=page.get_by_role('heading', name='Thin Client environments', exact=True)).filter(
                        has=page.get_by_role('button', name='Load environments', exact=True)).last
                    row = panel.get_by_role('row').filter(has_text=first['id'])
                    expect(row).to_contain_text(first['activationCode'])
                    expect(row).to_contain_text('Lobby')
                    assert not outside and not errors, (outside, errors)
                    if viewport['width'] == 390:
                        row.get_by_role('radio').check()
                        panel.get_by_role('button', name='Delete environment').click()
                        expect(panel.get_by_text('Environment deleted')).to_be_visible()
                        expect(panel.get_by_text('No environments')).to_be_visible()
                    assert page.locator('html').evaluate('el=>el.scrollWidth<=window.innerWidth+1')
                    ctx.close()
            refused('ResourceNotFoundException', lambda: sdk.get_environment(id=first['id']), 404)
            assert sdk.list_environments()['environments'] == []
        finally:
            if team.process is not None:
                team.stop()
    print('WorkSpaces Thin Client environments, activation codes, client tokens, refusals, participant policy, restart and console panel passed.')


if __name__ == '__main__':
    main()
