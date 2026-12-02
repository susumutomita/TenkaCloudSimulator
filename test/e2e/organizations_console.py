"""Create, move and govern a local account through Cloudscape and read its real parent through Scalar and boto3."""
import hashlib
import json
import os
from pathlib import Path
import re
import tempfile
from urllib.parse import urlsplit

from playwright.sync_api import expect, sync_playwright
from aws_catalog import Team, refused


def choose(page, label, option):
    page.get_by_role('button', name=re.compile('^'+re.escape(label))).click()
    page.get_by_role('option', name=re.compile('^'+re.escape(option))).click()


def scalar_parent(context, team, account):
    target = 'AWSOrganizationsV20161128.ListParents'
    with context.new_page() as page:
        with page.expect_response(lambda res: res.url == team.endpoint+'/_simulator/docs/catalog/organizations.json') as response:
            page.goto(team.endpoint+'/_simulator/docs/catalog.html?api=organizations')
        summary = response.value.json()['paths']['/']['post']['summary']
        page.get_by_role('link', name='post /', exact=True).click()
        page.get_by_test_id('example-picker').click()
        page.get_by_role('option', name='X-Amz-Target: '+target, exact=True).click()
        page.get_by_role('button', name='Test Request (post /)', exact=True).click()
        client = page.get_by_role('dialog').filter(has=page.get_by_role('button', name='Close Client', exact=True))
        request = client.get_by_role('region', name='Request: '+summary, exact=True)
        if page.viewport_size['width'] > 390:
            request.get_by_role('tab', name='Headers', exact=True).press('Enter')
        row = request.get_by_role('row', name=re.compile('^Include X-Amz-Target in request'))
        row.get_by_role('button', name=re.compile('^AWSOrganizations')).click()
        page.get_by_role('menuitem', name=target, exact=True).click()
        expect(row.get_by_role('checkbox')).to_be_checked()
        if page.viewport_size['width'] > 390:
            request.get_by_role('tab', name='Body', exact=True).press('Enter')
        editor = request.locator('.cm-content[contenteditable=true]:visible')
        editor.click()
        editor.press('ControlOrMeta+a')
        payload = {'ChildId': account}
        page.keyboard.insert_text(json.dumps(payload))
        with page.expect_response(lambda res: res.url == team.endpoint+'/' and res.request.header_value('x-amz-target') == target) as sent:
            client.get_by_role('button', name=re.compile('^Send post request to ')).click()
        result = sent.value
        assert result.status == 200 and result.request.post_data_json == payload
        return result.json()['Parents']


def workflow(browser, width):
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            org = team.client('organizations')
            with browser.new_context(service_workers='block', viewport={'width':width,'height':900}) as ctx:
                outside, errors = [], []
                def guard(route):
                    url = urlsplit(route.request.url)
                    if url.scheme == 'http' and url.netloc == urlsplit(team.endpoint).netloc:
                        route.continue_()
                    else:
                        outside.append(url.hostname)
                        route.abort()
                ctx.route('**/*', guard)
                assert ctx.request.post(team.endpoint+'/_simulator/login', form={'token':team.token}, max_redirects=0).status == 303
                page = ctx.new_page()
                page.on('pageerror', lambda e: errors.append(str(e)))
                page.goto(team.endpoint+'/_simulator/console/#/catalog')
                choose(page, 'Catalog service', 'AWS Organizations')
                button = lambda name: page.get_by_role('button', name=name, exact=True)
                button('Create organization').click()
                unit_name = 'Engineering'
                page.get_by_label('New unit name', exact=True).fill(unit_name)
                button('Create organizational unit').click()
                expect(button(unit_name)).to_be_visible()
                root, = org.list_roots()['Roots']
                unit, = org.list_organizational_units_for_parent(ParentId=root['Id'])['OrganizationalUnits']
                page.get_by_label('New account name', exact=True).fill('Build')
                page.get_by_label('Account email', exact=True).fill('build@example.test')
                button('Create member account').click()
                expect(page.get_by_role('cell', name='Build', exact=True)).to_be_visible()
                account, = [a['Id'] for a in org.list_accounts()['Accounts'] if a.get('Name') == 'Build']
                button(unit_name).click()
                choose(page, 'Member to manage', 'Build')
                button('Move member here').click()
                expect(page.get_by_role('cell', name='Build', exact=True)).to_be_visible()
                assert scalar_parent(ctx,team,account) == org.list_parents(ChildId=account)['Parents'] == [{'Id':unit['Id'],'Type':'ORGANIZATIONAL_UNIT'}]
                content = json.dumps({'Version':'2012-10-17','Statement':{'Effect':'Deny','Action':'organizations:DescribeAccount','Resource':'*'}})
                page.get_by_label('New policy name', exact=True).fill('Guard')
                page.get_by_label('SCP document', exact=True).fill(content)
                button('Create policy').click()
                choose(page,'Organization policy','Guard')
                button('Attach policy').click()
                expect(page.get_by_role('cell',name='Guard',exact=True)).to_be_visible()
                policy, = [p for p in org.list_policies(Filter='SERVICE_CONTROL_POLICY')['Policies'] if p['Name']=='Guard']
                assert org.list_targets_for_policy(PolicyId=policy['Id'])['Targets'][0]['TargetId']==unit['Id']
                axe = os.environ.get('AXE_CORE_JS')
                if axe:
                    data = Path(axe).read_bytes()
                    assert hashlib.sha256(data).hexdigest() == 'e9e5863c33a874f09bc01acd9234b7e3c871479f5eef8802fa582544465e6d01'
                    page.evaluate(data.decode())
                    findings = page.evaluate("async () => (await axe.run(document,{runOnly:{type:'tag',values:['wcag2a','wcag2aa','wcag21a','wcag21aa']}})).violations.map(v=>[v.id,v.nodes.map(n=>n.target)])")
                    assert not findings, findings
                button('Detach policy').click()
                expect(page.get_by_role('cell',name='Guard',exact=True)).to_have_count(0)
                button('Delete policy').click(); button('Confirm').click()
                expect(page.get_by_text('DeletePolicy',exact=True)).to_be_visible()
                button('Remove member').click(); button('Confirm').click()
                expect(page.get_by_role('cell',name='Build',exact=True)).to_have_count(0)
                button('Delete empty unit').click(); button('Confirm').click()
                button('Delete organization').click(); button('Confirm').click()
                expect(button('Create organization')).to_be_visible()
                refused('AWSOrganizationsNotInUseException', org.describe_organization, 400)
                assert not outside and not errors, (outside,errors)
                print(f'{width}px Organizations UI, Scalar, SDK, cleanup passed. Accessibility check: {bool(axe)}.',flush=True)
        finally:
            team.stop()


if __name__ == '__main__':
    with sync_playwright() as pw, pw.chromium.launch(chromium_sandbox=True, executable_path=os.environ.get('CHROMIUM_EXECUTABLE')) as browser:
        for width in (1440,390):
            workflow(browser,width)
