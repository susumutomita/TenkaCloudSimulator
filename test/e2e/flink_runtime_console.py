"""Upgrade a Managed Service for Apache Flink runtime in the Cloudscape panel.

Run by hand (no CI step runs it): make build, then with boto3 and the Python
playwright package installed,
  CHROMIUM_EXECUTABLE=<chromium> <venv>/bin/python -B test/e2e/flink_runtime_console.py
Optional FLINK_SHOTS=<directory> keeps screenshots at 1440x960 and 390x844.

The browser signs in with the team's local token and uses only same-origin
requests. The SDK creates the application, the panel upgrades its runtime as a
new version, and the SDK and a Scalar Send of DescribeApplication read the same
stored state back. A Studio application offers no upgrade target. Both widths
are checked for horizontal overflow.
"""
import json
import os
from pathlib import Path
import re
from tempfile import TemporaryDirectory
from urllib.parse import urlsplit

from playwright.sync_api import expect, sync_playwright

from aws_catalog import Team
from reflow import assert_reflow

ROLE = 'arn:aws:iam::000000000000:role/flink-service'
TARGET = 'KinesisAnalytics_20180523.DescribeApplication'


def scalar_describe(context, team, name):
    """Reads the application through the embedded API reference's Send button."""
    with context.new_page() as page:
        spec_url = team.endpoint + '/_simulator/docs/catalog/kinesisanalyticsv2.json'
        with page.expect_response(lambda r: r.url == spec_url) as loaded:
            page.goto(team.endpoint + '/_simulator/docs/catalog.html?api=kinesisanalyticsv2')
        operation = loaded.value.json()['paths']['/']['post']
        page.get_by_role('link', name='post /', exact=True).click()
        page.get_by_test_id('example-picker').click()
        page.get_by_role('option', name='X-Amz-Target: ' + TARGET, exact=True).click()
        page.get_by_role('button', name='Test Request (post /)', exact=True).click()
        dialog = page.get_by_role('dialog').filter(has=page.get_by_role('button', name='Close Client', exact=True))
        request = dialog.get_by_role('region', name='Request: ' + operation['summary'], exact=True)
        request.get_by_role('tab', name='Headers', exact=True).press('Enter')
        row = request.get_by_role('row', name=re.compile('^Include X-Amz-Target in request'))
        row.get_by_role('button', name=re.compile('^KinesisAnalytics_20180523')).click()
        page.get_by_role('menuitem', name=TARGET, exact=True).click()
        expect(row.get_by_role('checkbox')).to_be_checked()
        request.get_by_role('tab', name='Body', exact=True).press('Enter')
        editor = request.locator('.cm-content[contenteditable=true]:visible')
        editor.click()
        editor.press('ControlOrMeta+a')
        payload = {'ApplicationName': name}
        page.keyboard.insert_text(json.dumps(payload))
        with page.expect_response(lambda r: r.url == team.endpoint + '/' and r.request.method == 'POST') as sent:
            dialog.get_by_role('button', name=re.compile('^Send post request to ')).click()
        response = sent.value
        assert response.status == 200 and response.request.post_data_json == payload
        assert response.request.header_value('x-amz-target') == TARGET
        return response.json()['ApplicationDetail']


def check_flink_runtime_console(browser, team, shots=None):
    sdk = team.client('kinesisanalyticsv2')
    sdk.create_application(ApplicationName='orders', RuntimeEnvironment='FLINK-1_15', ServiceExecutionRole=ROLE)
    sdk.create_application(ApplicationName='notebook', RuntimeEnvironment='ZEPPELIN-FLINK-3_0', ServiceExecutionRole=ROLE, ApplicationMode='INTERACTIVE')
    context = browser.new_context(service_workers='block', viewport={'width': 1440, 'height': 960})
    try:
        origin = urlsplit(team.endpoint)
        context.route('**/*', lambda route: route.continue_() if urlsplit(route.request.url)[:2] == origin[:2] else route.abort())
        assert context.request.post(team.endpoint + '/_simulator/login', form={'token': team.token}, max_redirects=0).status == 303
        page = context.new_page()
        page.goto(team.endpoint + '/_simulator/console/')
        page.get_by_role('button', name='Services', exact=True).click()
        page.get_by_role('menuitem', name='Service catalog', exact=True).click()
        page.get_by_role('button', name=re.compile('^Catalog service')).click()
        page.get_by_role('option', name=re.compile('^Amazon Managed Service for Apache Flink')).click()

        # A Studio application has no in-place upgrade target.
        page.get_by_role('row').filter(has_text='notebook').get_by_role('radio').check()
        expect(page.get_by_text('Studio and SQL applications cannot be upgraded in place.')).to_be_visible()
        expect(page.get_by_role('button', name='Upgrade runtime', exact=True)).to_be_disabled()

        page.get_by_role('row').filter(has_text='orders').get_by_role('radio').check()
        expect(page.get_by_text('Versions of orders: 1')).to_be_visible()
        page.get_by_role('button', name=re.compile('^Upgrade runtime to')).click()
        page.get_by_role('option', name='FLINK-1_20', exact=True).click()
        page.get_by_role('button', name='Upgrade runtime', exact=True).click()
        expect(page.get_by_text('Runtime upgraded as a new version')).to_be_visible()
        row = page.get_by_role('row').filter(has_text='orders')
        expect(row).to_contain_text('FLINK-1_20')
        expect(page.get_by_text('Versions of orders: 1, 2')).to_be_visible()
        assert_reflow(page)
        if shots:
            page.screenshot(path=str(Path(shots) / 'flink-runtime-1440.png'), full_page=True)

        detail = sdk.describe_application(ApplicationName='orders')['ApplicationDetail']
        assert detail['RuntimeEnvironment'] == 'FLINK-1_20' and detail['ApplicationVersionId'] == 2, detail
        first = sdk.describe_application_version(ApplicationName='orders', ApplicationVersionId=1)['ApplicationVersionDetail']
        assert first['RuntimeEnvironment'] == 'FLINK-1_15', first
        sent = scalar_describe(context, team, 'orders')
        assert sent['RuntimeEnvironment'] == 'FLINK-1_20' and sent['ApplicationVersionId'] == 2, sent

        page.set_viewport_size({'width': 390, 'height': 844})
        assert_reflow(page)
        expect(row).to_contain_text('FLINK-1_20')
        if shots:
            page.screenshot(path=str(Path(shots) / 'flink-runtime-390.png'), full_page=True)
    finally:
        context.close()
        for name in ('orders', 'notebook'):
            stamp = sdk.describe_application(ApplicationName=name)['ApplicationDetail']['CreateTimestamp']
            sdk.delete_application(ApplicationName=name, CreateTimestamp=stamp)


if __name__ == '__main__':
    executable = Path(os.environ['CHROMIUM_EXECUTABLE']).resolve(strict=True)
    with TemporaryDirectory(prefix='flink-browser-') as directory, sync_playwright() as playwright:
        team = Team(directory)
        team.start()
        try:
            with playwright.chromium.launch(
                    executable_path=str(executable), chromium_sandbox=True,
                    args=['--proxy-server=http://127.0.0.1:9', '--proxy-bypass-list=127.0.0.1',
                          '--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1']) as browser:
                check_flink_runtime_console(browser, team, os.environ.get('FLINK_SHOTS'))
        finally:
            team.stop()
    print('Flink runtime upgrade in the console at 1440x960 and 390x844, SDK readback and Scalar Send passed')
