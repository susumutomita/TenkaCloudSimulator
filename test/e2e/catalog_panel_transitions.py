"""Exercise children listed without their parent, a replacing edit, service refusals, sandbox expiry and catalog panel unmounts."""
import json
import os
import re
import shutil
import tempfile
from urllib.parse import urlsplit

from playwright.sync_api import expect, sync_playwright

from aws_catalog import Team


def select_service(page, descriptors, model):
    service = next(d for d in descriptors if d['model'] == model)
    label = f"{service['title']} {len(service['operations'])} / {service['officialOperations']} official operations"
    page.get_by_role('button', name=re.compile('^Catalog service')).click()
    page.get_by_role('option', name=label, exact=True).click()


def check_children_of_every_parent(page, team, descriptors):
    """A list of the children of every parent offers no parent: a form asks for it, and a row names its own."""
    def tab(name):
        page.get_by_role('tab', name=name, exact=True).click()

    def create(kind, **fields):
        page.get_by_role('button', name='Create ' + kind, exact=True).first.click()
        for name, value in fields.items():
            page.locator('#catalog-field-' + name).fill(value)
        with page.expect_response(lambda r: r.request.method == 'PUT') as created:
            page.get_by_role('button', name='Create', exact=True).click()
        assert created.value.status == 201, created.value.text()
        expect(page.get_by_text('Resource created.', exact=True)).to_be_visible()
        return created.value

    select_service(page, descriptors, 'nova-act')
    create('workflow definition', name='shop')
    tab('Workflow runs')
    run = create('workflow run', modelId='nova-act-latest', clientInfo='{"compatibilityVersion": 1}').json()['workflowRunId']
    tab('Sessions')
    session = create('session').json()['sessionId']
    tab('Acts')
    page.locator('#catalog-scope-workflowDefinitionName').fill('shop')
    page.get_by_role('button', name='List', exact=True).click()
    act = create('act', workflowRunId=run, sessionId=session, task='Put milk in the cart').json()['actId']
    page.get_by_role('link', name=act, exact=True).click()
    page.get_by_role('button', name='Edit', exact=True).click()
    page.locator('#catalog-field-status').click()
    page.get_by_role('option', name='FAILED', exact=True).click()
    with page.expect_response(lambda r: r.request.method == 'PUT') as updated:
        page.get_by_role('button', name='Save changes', exact=True).click()
    assert updated.value.status == 200 and urlsplit(updated.value.url).path == f'/workflow-definitions/shop/workflow-runs/{run}/sessions/{session}/acts/{act}'
    expect(page.get_by_text('Resource updated.', exact=True)).to_be_visible()
    expect(page.get_by_text('FAILED', exact=True).first).to_be_visible()
    page.get_by_role('navigation', name='Catalog location').get_by_role('link').nth(1).click()

    # Two groups have a schedule of the same name. The deletion takes the one of the row.
    trust = {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Principal': {'Service': 'scheduler.amazonaws.com'}, 'Action': 'sts:AssumeRole'}]}
    role = team.client('iam').create_role(RoleName='nightly', AssumeRolePolicyDocument=json.dumps(trust))['Role']['Arn']
    scheduler = team.client('scheduler')
    scheduler.create_schedule_group(Name='ops')
    for group in ('default', 'ops'):
        scheduler.create_schedule(Name='nightly', GroupName=group, ScheduleExpression='rate(1 day)', FlexibleTimeWindow={'Mode': 'OFF'}, State='DISABLED',
                                  Target={'Arn': 'arn:aws:sqs:us-east-1:000000000000:nightly', 'RoleArn': role})
    select_service(page, descriptors, 'scheduler')
    tab('Schedules')
    page.get_by_role('row').filter(has_text='schedule/ops/nightly').get_by_role('link', name='nightly', exact=True).click()
    page.get_by_role('button', name='Delete', exact=True).click()
    page.get_by_role('dialog').get_by_role('button', name='Delete', exact=True).click()
    expect(page.get_by_text('Resource deleted.', exact=True)).to_be_visible()
    assert [s['GroupName'] for s in scheduler.list_schedules()['Schedules']] == ['default']


def check_replacing_edit(page, team, descriptors):
    """UpdateGuardrail removes what a request leaves out. The edit of one field keeps the rest."""
    bedrock = team.client('bedrock')
    made = bedrock.create_guardrail(
        name='advice', description='first', blockedInputMessaging='No.', blockedOutputsMessaging='No answer.',
        kmsKeyId='arn:aws:kms:us-east-1:000000000000:key/00000000-0000-0000-0000-000000000000',
        topicPolicyConfig={'topicsConfig': [{'name': 'Investing', 'definition': 'Advice.', 'type': 'DENY'}], 'tierConfig': {'tierName': 'CLASSIC'}},
        wordPolicyConfig={'wordsConfig': [{'text': 'stock'}], 'managedWordListsConfig': [{'type': 'PROFANITY'}]},
        contentPolicyConfig={'filtersConfig': [{'type': 'HATE', 'inputStrength': 'HIGH', 'outputStrength': 'LOW'}]})['guardrailId']

    def read():
        found = bedrock.get_guardrail(guardrailIdentifier=made)
        return {k: v for k, v in found.items() if k not in ('ResponseMetadata', 'updatedAt')}

    before = read()
    assert {'kmsKeyArn', 'topicPolicy', 'wordPolicy', 'contentPolicy'} <= set(before), before
    select_service(page, descriptors, 'bedrock')
    page.get_by_role('tab', name='Guardrails', exact=True).click()
    page.get_by_role('link', name='advice', exact=True).click()
    page.get_by_role('button', name='Edit', exact=True).click()
    page.locator('[id="catalog-field-description"]').fill('second')
    page.get_by_role('button', name='Save changes', exact=True).click()
    expect(page.get_by_text('Resource updated.')).to_be_visible()
    after = read()
    assert after == {**before, 'description': 'second'}, (before, after)
    bedrock.delete_guardrail(guardrailIdentifier=made)
    page.get_by_role('navigation', name='Catalog location').get_by_role('link').nth(1).click()


def check_catalog_panel_transitions(page, team, descriptors):
    """Check native service refusals and panel cleanup with a fresh sandbox."""
    def select(model):
        select_service(page, descriptors, model)

    def heading(name):
        return page.get_by_role('heading', name=name, exact=True)

    select('iot')
    expect(heading('IoT certificates')).to_be_visible()
    select('managedblockchain')
    expect(heading('Fabric networks')).to_be_visible()
    expect(heading('IoT certificates')).to_have_count(0)
    capabilities = team.endpoint + '/_simulator/v1/capabilities'
    with page.expect_response(lambda r: r.url == capabilities and r.status == 200) as verified:
        with page.expect_response(lambda r: r.url == team.endpoint + '/accounts') as response:
            select('securityhub')
    assert verified.value.request.method == 'GET'
    denied = response.value
    assert denied.request.method == 'GET' and denied.status == 401
    assert denied.headers['x-amzn-errortype'].split(':')[0] == 'InvalidAccessException'
    expect(page.get_by_text('Security Hub is not enabled in this Region', exact=True)).to_be_visible()
    expect(page.get_by_role('button', name='Enable Security Hub with the default standards', exact=True)).to_be_enabled()
    expect(heading('Fabric networks')).to_have_count(0)
    expect(page.get_by_label('Access token', exact=True)).to_have_count(0)

    # Refresh the mounted panel alone. Selecting a new view also starts the
    # action-target table, which can independently trigger a sign-in redirect.
    refresh = page.get_by_role('button', name='Refresh', exact=True).filter(has_text='Refresh')
    expect(refresh).to_be_enabled()
    signed_out = page.evaluate("async () => (await fetch('/_simulator/logout', {method: 'POST', credentials: 'same-origin'})).status")
    assert signed_out == 204
    with page.expect_response(lambda r: r.url == capabilities and r.status == 401):
        with page.expect_response(lambda r: r.url == team.endpoint + '/accounts' and r.status == 401):
            refresh.click()
    expect(page.get_by_label('Access token', exact=True)).to_be_visible()


def run():
    with tempfile.TemporaryDirectory(prefix='catalog-panels-') as directory:
        team = Team(directory)
        try:
            team.start()
            discovery = team.control('GET', '/_simulator/v1/capabilities')
            descriptors = team.control('GET', discovery['services']['catalog']['descriptors'])['services']
            outside, errors = [], []

            def local_only(route):
                target = urlsplit(route.request.url)
                if (target.scheme, target.netloc) != ('http', urlsplit(team.endpoint).netloc):
                    outside.append(target.scheme)
                    route.abort()
                else:
                    route.continue_()

            with sync_playwright() as p, p.chromium.launch(
                executable_path=os.environ.get('CHROMIUM_EXECUTABLE') or shutil.which('chromium'),
                chromium_sandbox=True,
            ) as browser:
                context = browser.new_context(service_workers='block', viewport={'width': 1440, 'height': 1000})
                context.route('**/*', local_only)
                page = context.new_page()
                page.on('pageerror', lambda error: errors.append(type(error).__name__))
                page.goto(team.endpoint + '/_simulator/console/')
                page.get_by_label('Access token', exact=True).fill(team.token)
                page.get_by_role('button', name='Open sandbox', exact=True).click()
                page.get_by_role('button', name='Services', exact=True).click()
                page.get_by_role('menuitem', name='Service catalog', exact=True).click()
                expect(page.get_by_role('heading', level=1, name='AWS service catalog')).to_be_visible()
                check_children_of_every_parent(page, team, descriptors)
                check_replacing_edit(page, team, descriptors)
                check_catalog_panel_transitions(page, team, descriptors)
                assert not outside and not errors, (outside, errors)
        finally:
            if team.process is not None:
                team.stop()


if __name__ == '__main__':
    run()
