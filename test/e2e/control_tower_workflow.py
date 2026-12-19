"""Drive the AWS Control Tower enabled-control workflow through boto3 and the real console, across a restart.

Run by hand against dist/tenkacloud-simulator (no CI step runs it). Controls are
operator-supplied synthetic fixture data, not AWS control definitions; enabling one
stores a governance record and deploys nothing.
"""
import os
import re
import tempfile
from urllib.parse import urlsplit

from botocore.exceptions import ClientError
from playwright.sync_api import expect, sync_playwright
from aws_catalog import Team
from control_tower import GLOBAL_CONTROL, REGIONAL_CONTROL, controls_flags


def choose(page, label, option):
    page.get_by_role('button', name=re.compile('^' + re.escape(label))).click()
    page.get_by_role('option', name=re.compile('^' + re.escape(option))).click()


def code(call):
    try:
        call()
    except ClientError as error:
        return error.response['Error']['Code'], error.response['ResponseMetadata']['HTTPStatusCode']
    raise AssertionError('the call succeeded')


def main():
    with tempfile.TemporaryDirectory() as directory, controls_flags() as flags, sync_playwright() as pw:
        team = Team(directory)
        team.start(flags)
        try:
            org = team.client('organizations')
            org.create_organization(FeatureSet='ALL')
            root = org.list_roots()['Roots'][0]['Id']
            ou = org.create_organizational_unit(ParentId=root, Name='Workloads')['OrganizationalUnit']
            child = org.create_organizational_unit(ParentId=ou['Id'], Name='Prod')['OrganizationalUnit']
            sdk = team.client('controltower')
            catalog = team.client('controlcatalog')
            assert [c['Arn'] for c in catalog.list_controls()['Controls']] == [GLOBAL_CONTROL, REGIONAL_CONTROL]
            enabled = sdk.enable_control(controlIdentifier=GLOBAL_CONTROL, targetIdentifier=ou['Arn'],
                                         parameters=[{'key': 'AllowedRegions', 'value': ['us-east-1']}])['arn']
            assert code(lambda: sdk.enable_control(controlIdentifier=GLOBAL_CONTROL, targetIdentifier=ou['Arn'])) == ('ValidationException', 400)
            assert code(lambda: team.client('controltower', region='ap-northeast-1').enable_control(
                controlIdentifier=REGIONAL_CONTROL, targetIdentifier=ou['Arn'])) == ('ValidationException', 400)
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
                choose(page, 'Catalog service', 'AWS Control Tower')
                expect(page.get_by_text(enabled, exact=True)).to_be_visible()
                # Enable a control in the console and see it through the SDK.
                choose(page, 'Control', 'Synthetic regional fixture control')
                page.get_by_label('Organizational unit ARN').fill(child['Arn'])
                page.get_by_role('button', name='Enable control', exact=True).click()
                expect(page.get_by_text('Control enabled: ').first).to_be_visible()
                listed = sdk.list_enabled_controls(targetIdentifier=ou['Arn'], includeChildren=True)['enabledControls']
                assert sorted(e['controlIdentifier'] for e in listed) == [GLOBAL_CONTROL, REGIONAL_CONTROL], listed
                page.get_by_role('row').filter(has_text=enabled).get_by_role('button', name='Disable', exact=True).click()
                page.get_by_role('dialog').get_by_role('button', name='Disable', exact=True).click()
                expect(page.get_by_text('Control disabled.')).to_be_visible()
                assert code(lambda: sdk.get_enabled_control(enabledControlIdentifier=enabled)) == ('ResourceNotFoundException', 404)
                expect(page.get_by_role('cell', name='DISABLE_CONTROL', exact=True)).to_be_visible()
                page.set_viewport_size({'width': 390, 'height': 844})
                assert page.locator('html').evaluate('el=>el.scrollWidth<=window.innerWidth+1')
                assert not errors and not outside, (errors, outside)
            team.stop()
            team.start(flags)
            sdk = team.client('controltower')
            listed = sdk.list_enabled_controls()['enabledControls']
            assert [e['controlIdentifier'] for e in listed] == [REGIONAL_CONTROL] and listed[0]['targetIdentifier'] == child['Arn'], listed
            kinds = [o['operationType'] for o in sdk.list_control_operations()['controlOperations']]
            assert kinds == ['DISABLE_CONTROL', 'ENABLE_CONTROL', 'ENABLE_CONTROL'], kinds
        finally:
            if team.process is not None:
                team.stop()
    print('Control Tower workflow passed')


if __name__ == '__main__':
    main()
