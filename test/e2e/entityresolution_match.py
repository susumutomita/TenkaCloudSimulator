"""Drive Entity Resolution record matching through boto3, the console, Scalar and a restart.

Run by hand against dist/tenkacloud-simulator (CI does not run this script; the
catalog fixture runs through aws_catalog_fixtures.py). Needs boto3, playwright
and a Chromium binary (CHROMIUM_EXECUTABLE; CHROMIUM_NO_SANDBOX=1 when running as root).
"""
import os
from pathlib import Path
import re
import tempfile
from urllib.parse import urlsplit

from playwright.sync_api import expect, sync_playwright
from aws_catalog import Team

TABLE = 'arn:aws:glue:us-east-1:000000000000:table/crm/customers'
ROLE = 'arn:aws:iam::000000000000:role/entity-resolution'


def choose(page, label, option, exact=True):
    page.get_by_role('button', name=re.compile('^' + re.escape(label))).click()
    name = option if exact else re.compile('^' + re.escape(option))
    page.get_by_role('option', name=name, exact=exact or None).first.click()


def record(sdk, record_id, **attrs):
    return sdk.generate_match_id(workflowName='people', records=[
        {'inputSourceARN': TABLE, 'uniqueId': record_id, 'recordAttributeMap': attrs}])['matchGroups'][0]


def main():
    with tempfile.TemporaryDirectory() as directory, sync_playwright() as pw:
        team = Team(directory)
        team.start()
        try:
            sdk = team.client('entityresolution')
            sdk.create_schema_mapping(schemaName='customers', mappedInputFields=[
                {'fieldName': 'id', 'type': 'UNIQUE_ID'},
                {'fieldName': 'email', 'type': 'EMAIL_ADDRESS', 'matchKey': 'email'},
                {'fieldName': 'phone', 'type': 'PHONE_NUMBER', 'matchKey': 'phone'}])
            workflow = sdk.create_matching_workflow(
                workflowName='people', inputSourceConfig=[{'inputSourceARN': TABLE, 'schemaName': 'customers', 'applyNormalization': True}],
                outputSourceConfig=[{'outputS3Path': 's3://results/out', 'output': [{'name': 'email'}]}],
                resolutionTechniques={'resolutionType': 'RULE_MATCHING', 'ruleBasedProperties': {
                    'attributeMatchingModel': 'ONE_TO_ONE', 'rules': [
                        {'ruleName': 'by-email', 'matchingKeys': ['email']},
                        {'ruleName': 'by-phone', 'matchingKeys': ['phone']}]}},
                roleArn=ROLE)['workflowArn']
            first = record(sdk, 'r1', email='A@Example.com', phone='555-0100')
            assert len(first['records']) == 1 and first['matchRule'] == ''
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
                choose(page, 'Catalog service', 'AWS Entity Resolution', exact=False)
                choose(page, 'Matching workflow', 'people')
                choose(page, 'Input source', TABLE)
                page.get_by_label('Unique ID').fill('r2')
                page.get_by_label('Record attributes').fill('email= a@example.com \nphone=')
                page.get_by_role('button', name='Match record', exact=True).click()
                expect(page.get_by_text('by-email', exact=True).first).to_be_visible()
                expect(page.get_by_role('cell', name='r1', exact=True)).to_be_visible()
                expect(page.get_by_role('cell', name='r2', exact=True)).to_be_visible()
                page.set_viewport_size({'width': 390, 'height': 844})
                assert page.locator('html').evaluate('el=>el.scrollWidth<=window.innerWidth+1')
                reference = ctx.new_page()
                reference.goto(team.endpoint + '/_simulator/docs/catalog.html?api=entityresolution')
                reference.get_by_text('ListMatchingWorkflows', exact=True).first.click()
                reference.get_by_role('button', name='Test Request (get /matchingworkflows)', exact=True).click()
                expect(reference.get_by_text('X-Simulator-Service').first).to_be_visible()
                reference.wait_for_timeout(1000)
                with reference.expect_response(lambda r: urlsplit(r.url).path == '/matchingworkflows' and r.request.method == 'GET') as response:
                    reference.get_by_role('button', name=re.compile('^Send get request to ')).click()
                pending = response.value
                assert pending.status == 200 and any(w['workflowArn'] == workflow for w in pending.json()['workflowSummaries']), (pending.status, pending.request.headers, pending.text())
                assert not outside and not errors, (outside, errors)
                ctx.close()
            # The console record is the same one the SDK reads: it joined the first group.
            joined = record(sdk, 'r2', email='ignored')
            assert [r['recordId'] for r in joined['records']] == ['r1', 'r2'] and joined['matchRule'] == 'by-email'
            team.stop()
            team.start()
            sdk = team.client('entityresolution')
            again = record(sdk, 'r3', phone='(555) 010-0')
            assert [r['recordId'] for r in again['records']] == ['r1', 'r2', 'r3'] and again['matchRule'] == 'by-phone'
            assert again['matchId'] == first['matchId']
            sdk.delete_matching_workflow(workflowName='people')
            sdk.delete_schema_mapping(schemaName='customers')
            assert not sdk.list_matching_workflows()['workflowSummaries'] and not sdk.list_schema_mappings()['schemaList']
        finally:
            team.stop()
    print('Entity Resolution schema, workflow, console match, Scalar list, restart and cleanup passed.')


if __name__ == '__main__':
    main()
