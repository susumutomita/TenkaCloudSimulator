"""Drive the Launch Wizard workflow through boto3 and the real console, across a restart.

Run by hand against dist/tenkacloud-simulator (no CI step runs it). Workloads are
operator-supplied local fixture definitions, not AWS content.
"""
import os
import re
import tempfile
from urllib.parse import urlsplit

from botocore.exceptions import ClientError
from playwright.sync_api import expect, sync_playwright
from aws_catalog import Team
from launch_wizard import PATTERN, VALID_SPECIFICATIONS, WORKLOAD, workloads_flags


def choose(page, label, option):
    page.get_by_role('button', name=re.compile('^' + re.escape(label))).click()
    page.get_by_role('option', name=re.compile('^' + re.escape(option))).click()


def error_code(function):
    try:
        function()
    except ClientError as error:
        return error.response['Error']['Code']
    raise AssertionError('the call succeeded')


def main():
    with tempfile.TemporaryDirectory() as directory, workloads_flags() as flags, sync_playwright() as pw:
        team = Team(directory)
        team.start(flags)
        try:
            sdk = team.client('launch-wizard')
            create = dict(workloadName=WORKLOAD, deploymentPatternName=PATTERN, specifications=VALID_SPECIFICATIONS)
            assert error_code(lambda: sdk.create_deployment(name='dry', dryRun=True, **create)) == 'DryRunOperation'
            assert error_code(lambda: sdk.create_deployment(name='bad', workloadName=WORKLOAD, deploymentPatternName=PATTERN,
                                                            specifications={'KeyPairName': 'k'})) == 'ValidationException'
            kept = sdk.create_deployment(name='sdk-made', **create)['deploymentId']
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
                choose(page, 'Catalog service', 'AWS Launch Wizard')
                # The deployment made through the SDK is listed with its status.
                expect(page.get_by_text(kept, exact=True)).to_be_visible()
                expect(page.get_by_text('FAILED', exact=True).first).to_be_visible()
                # The selected pattern's fields come from the operator file.
                expect(page.get_by_text('EbsKmsKeyArn', exact=True)).to_be_visible()
                page.get_by_label('Deployment name').fill('console-made')
                page.get_by_label('Specifications (JSON object of strings)').fill('{"KeyPairName":"k","EnableEbsVolumeEncryption":"No"}')
                page.get_by_role('button', name='Dry run', exact=True).click()
                expect(page.get_by_text('Dry run passed: the request would be accepted.')).to_be_visible()
                assert len(sdk.list_deployments()['deployments']) == 1
                page.get_by_role('button', name='Create deployment', exact=True).click()
                expect(page.get_by_text('Deployment recorded.', exact=False)).to_be_visible()
                names = sorted(d['name'] for d in sdk.list_deployments()['deployments'])
                assert names == ['console-made', 'sdk-made'], names
                # Selecting a deployment shows its events, including the provisioning failure.
                page.get_by_role('row').filter(has_text=kept).get_by_role('radio').click()
                expect(page.get_by_text('ResourceProvisioning', exact=True)).to_be_visible()
                page.get_by_role('button', name='Delete', exact=True).click()
                page.get_by_role('dialog').get_by_role('button', name='Delete', exact=True).click()
                expect(page.get_by_text('Deployment deleted: DELETED')).to_be_visible()
                assert error_code(lambda: sdk.get_deployment(deploymentId=kept)) == 'ResourceNotFoundException'
                page.set_viewport_size({'width': 390, 'height': 844})
                assert page.locator('html').evaluate('el=>el.scrollWidth<=window.innerWidth+1')
                assert not errors and not outside, (errors, outside)
            team.stop()
            team.start(flags)
            sdk = team.client('launch-wizard')
            remaining = sdk.list_deployments()['deployments']
            assert [d['name'] for d in remaining] == ['console-made'] and remaining[0]['status'] == 'FAILED', remaining
            events = sdk.list_deployment_events(deploymentId=remaining[0]['id'])['deploymentEvents']
            assert [e['status'] for e in events] == ['COMPLETED', 'FAILED'], events
            assert sdk.delete_deployment(deploymentId=remaining[0]['id'])['status'] == 'DELETED'
            assert sdk.list_deployments()['deployments'] == []
        finally:
            if team.process is not None:
                team.stop()
    print('Launch Wizard workflow passed')


if __name__ == '__main__':
    main()
