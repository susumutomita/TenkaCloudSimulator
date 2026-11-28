"""Exercise the managed-node inventory GUI and embedded Scalar using a real role handoff."""
import json
import os
from http.client import HTTPConnection
from pathlib import Path
import re
import shutil
from urllib.parse import urlsplit

import boto3
from botocore.auth import SigV4Auth
from botocore.awsrequest import AWSRequest
from botocore.config import Config
from botocore.credentials import Credentials
from playwright.sync_api import expect, sync_playwright


MEDIA = 'application/x-amz-json-1.1'
PREFIX = 'AmazonSSM.'
CAPTURE = '2026-01-15T12:00:00Z'


def sign_in(context, endpoint, credentials, region, instance_id):
    origin = urlsplit(endpoint)
    assert origin.scheme == 'http' and origin.hostname == '127.0.0.1' and origin.port
    path = '/_simulator/v1/console-handoffs'
    data = json.dumps({'InventoryInstanceId': instance_id, 'Region': region}).encode()
    request = AWSRequest(method='POST', url=endpoint + path, data=data, headers={'Content-Type': 'application/json'})
    role = Credentials(credentials['aws_access_key_id'], credentials['aws_secret_access_key'],
                       credentials['aws_session_token'])
    SigV4Auth(role, 'sts', region).add_auth(request)
    connection = HTTPConnection(origin.hostname, origin.port, timeout=15)
    try:
        connection.request('POST', path, data, dict(request.headers))
        issued = connection.getresponse()
        assert issued.status == 200, ('inventory handoff', issued.status)
        code = json.load(issued)['Code']
    finally:
        connection.close()
    response = context.request.post(endpoint + '/_simulator/login', headers={'Origin': endpoint},
                                    form={'handoff': code}, max_redirects=0)
    assert response.status == 303, ('redeem inventory handoff', response.status)
    destination = response.headers['location']
    assert destination == '/_simulator/console/#/ssm-inventory?region=' + region
    response.dispose()
    return endpoint + destination


def observe(page, endpoint, operation, action, expected_status=200):
    target = PREFIX + operation
    with page.expect_response(lambda res: res.url == endpoint + '/' and res.request.method == 'POST'
                              and res.request.headers.get('x-amz-target') == target) as sent:
        action()
    response = sent.value
    headers = response.request.all_headers()
    assert response.status == expected_status, (operation, response.status)
    assert headers['content-type'].split(';')[0] == MEDIA and headers.get('cookie')
    assert not {'authorization', 'x-amz-security-token', 'x-simulator-token', 'x-simulator-principal'} & headers.keys()
    assert response.request.redirected_from is None
    return response.request.post_data_json, response.json()


def scalar_send(context, endpoint, operation, payload, status, errors):
    page = context.new_page()
    try:
        page.on('pageerror', lambda _: errors.append('Scalar script error'))
        with page.expect_response(lambda res: res.url == endpoint + '/_simulator/docs/ssm-inventory.json') as loaded:
            page.goto(endpoint + '/_simulator/docs/ssm-inventory.html')
        spec = loaded.value.json()['paths']['/']['post']
        assert operation in spec['requestBody']['content'][MEDIA]['examples']
        page.get_by_role('button', name='Test Request (post /)', exact=True).click()
        dialog = page.get_by_role('dialog').filter(has=page.get_by_role('button', name='Close Client', exact=True))
        request = dialog.get_by_role('region', name='Request: ' + spec['summary'], exact=True)
        request.get_by_role('tab', name='Headers', exact=True).press('Enter')
        row = request.get_by_role('row', name=re.compile('^Include X-Amz-Target in request'))
        row.get_by_role('button', name=re.compile(r'^AmazonSSM\.')).click()
        page.get_by_role('menuitem', name=PREFIX + operation, exact=True).click()
        expect(row.get_by_role('checkbox')).to_be_checked()
        request.get_by_role('tab', name='Body', exact=True).press('Enter')
        editor = request.locator('.cm-content[contenteditable=true]:visible')
        editor.click()
        editor.press('ControlOrMeta+a')
        page.keyboard.insert_text(json.dumps(payload))
        assert json.loads(editor.inner_text()) == payload
        transmitted, result = observe(page, endpoint, operation,
            dialog.get_by_role('button', name=re.compile('^Send post request to ')).click, status)
        assert transmitted == payload
        panel = dialog.locator('.response-section-content-body').filter(
            has=page.get_by_role('link', name='Download Response Body', exact=True))
        expect(panel).to_be_visible()
        expect(panel).to_contain_text(result.get('__type') or ('Entries' if 'Entries' in result else '{'))
        return result
    finally:
        page.close()


def run(*, endpoint, credentials, region, instance_id, expected_entries, work_dir):
    assert urlsplit(endpoint).hostname == '127.0.0.1'
    ssm = boto3.client('ssm', endpoint_url=endpoint, region_name=region, **credentials,
                       config=Config(retries={'max_attempts': 0}, connect_timeout=5, read_timeout=30, proxies={}))
    browser_type = 'Custom:AcceptanceBrowser'
    scalar_type = 'Custom:AcceptanceScalar'
    console_rows = [{'Name': 'inventory-console-row', 'Version': '1'}]
    scalar_rows = [{'Name': 'inventory-scalar-row', 'Version': '2'}]
    for name in (browser_type, scalar_type):
        assert ssm.list_inventory_entries(InstanceId=instance_id, TypeName=name)['Entries'] == []
    errors, external, scalar_results, screens = [], [], [], []
    try:
        with sync_playwright() as p:
            executable = os.environ.get('CHROMIUM_EXECUTABLE') or shutil.which('chromium')
            with p.chromium.launch(executable_path=executable, chromium_sandbox=True) as browser:
                for lang, width in [('en', 1440), ('ja', 390)]:
                    ctx = browser.new_context(service_workers='block', locale=lang, viewport={'width': width, 'height': 900})
                    try:
                        ctx.add_init_script("localStorage.setItem('tenkacloud-simulator-locale'," + json.dumps(lang) + ")")

                        def guard(route):
                            url = urlsplit(route.request.url)
                            if (url.scheme, url.netloc) == ('http', urlsplit(endpoint).netloc):
                                route.continue_()
                            else:
                                external.append(url.hostname)
                                route.abort()

                        ctx.route('**/*', guard)
                        page = ctx.new_page()
                        page.on('pageerror', lambda _: errors.append('console script error'))
                        page.goto(sign_in(ctx, endpoint, credentials, region, instance_id))
                        english = lang == 'en'
                        heading = 'Custom inventory' if english else 'カスタムインベントリ'
                        expect(page.get_by_role('heading', name=heading, exact=True)).to_be_visible()
                        name_input = page.get_by_label('Inventory type' if english else 'インベントリタイプ', exact=True)
                        name_input.fill(expected_entries['TypeName'])
                        view = page.get_by_role('button', name='View entries' if english else 'エントリを表示', exact=True)
                        payload, result = observe(page, endpoint, 'ListInventoryEntries', view.click)
                        assert payload['InstanceId'] == instance_id and result['Entries'] == expected_entries['Entries']
                        for row in expected_entries['Entries']:
                            expect(page.get_by_role('cell', name=row['Name'], exact=True)).to_be_visible()
                        name_input.fill(browser_type)
                        if english:
                            page.get_by_label('Capture time (UTC)', exact=True).fill(CAPTURE)
                            page.get_by_label('Entries (JSON)', exact=True).fill(json.dumps(console_rows))
                            with page.expect_response(lambda res: res.url == endpoint + '/' and
                                    res.request.headers.get('x-amz-target') == PREFIX + 'ListInventoryEntries') as refresh:
                                put, receipt = observe(page, endpoint, 'PutInventory',
                                                       page.get_by_role('button', name='Save entries', exact=True).click)
                            assert put['InstanceId'] == instance_id and put['Items'][0]['Content'] == console_rows and receipt == {}
                            assert refresh.value.status == 200 and refresh.value.json()['Entries'] == console_rows
                            assert ssm.list_inventory_entries(InstanceId=instance_id, TypeName=browser_type)['Entries'] == console_rows
                        else:
                            _, saved = observe(page, endpoint, 'ListInventoryEntries', view.click)
                            assert saved['Entries'] == console_rows
                        expect(page.get_by_role('cell', name=console_rows[0]['Name'], exact=True)).to_be_visible()
                        assert page.evaluate('document.documentElement.scrollWidth <= window.innerWidth + 1')
                        screens.append({'locale': lang, 'width': width})
                        if english:
                            put = {'InstanceId': instance_id, 'Items': [{'TypeName': scalar_type, 'SchemaVersion': '1.0',
                                    'CaptureTime': CAPTURE, 'Content': scalar_rows}]}
                            get = {'InstanceId': instance_id, 'TypeName': scalar_type, 'MaxResults': 1}
                            assert scalar_send(ctx, endpoint, 'PutInventory', put, 200, errors) == {}
                            assert scalar_send(ctx, endpoint, 'ListInventoryEntries', get, 200, errors)['Entries'] == scalar_rows
                            assert ssm.list_inventory_entries(InstanceId=instance_id, TypeName=scalar_type)['Entries'] == scalar_rows
                            other = 'i-' + ('0' if instance_id[-1] != '0' else '1') * 17
                            assert other != instance_id
                            denied = scalar_send(ctx, endpoint, 'ListInventoryEntries', {**get, 'InstanceId': other}, 403, errors)
                            assert denied['__type'] == 'AccessDeniedException' and 'Entries' not in denied
                            scalar_results.extend([['PutInventory', 200], ['ListInventoryEntries', 200], ['ListInventoryEntries', 403]])
                    finally:
                        ctx.close()
        assert not errors and not external, (errors, external)
    finally:
        for name in (browser_type, scalar_type):
            ssm.put_inventory(InstanceId=instance_id, Items=[{'TypeName': name, 'SchemaVersion': '1.0',
                              'CaptureTime': CAPTURE, 'Content': []}])
            assert ssm.list_inventory_entries(InstanceId=instance_id, TypeName=name)['Entries'] == []
    receipt = {'passed': True, 'screens': screens, 'scalar': scalar_results,
               'stockSDKReadback': True, 'cleared': True, 'externalRequests': len(external)}
    (Path(work_dir) / 'inventory-browser.json').write_text(json.dumps(receipt, indent=2) + '\n')
    return receipt
