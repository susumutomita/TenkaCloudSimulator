"""Read the same measured Cost Explorer reports through Cloudscape, Scalar and boto3."""
from contextlib import closing
import json
import os
import re
import tempfile
from urllib.parse import urlsplit

from playwright.sync_api import expect, sync_playwright

from aws_catalog import Team
from cost_explorer import FLAGS, capture_twice, cleanup


PREFIX = 'AWSInsightsIndexService.'
MEDIA = 'application/x-amz-json-1.1'


def sdk_result(sdk, operation, payload):
    method = next(method for method, name in sdk.meta.method_to_api_mapping.items() if name == operation)
    result = getattr(sdk, method)(**payload)
    del result['ResponseMetadata']
    return result


def check_wire(response, team, sdk, operation, status=200):
    assert response.url == team.endpoint + '/' and response.request.method == 'POST'
    headers = response.request.all_headers()
    assert headers['x-amz-target'] == PREFIX + operation
    assert headers['content-type'].split(';')[0] == MEDIA
    assert headers.get('cookie') and not {'authorization', 'x-simulator-token'} & headers.keys()
    assert response.status == status, (operation, response.status, response.json())
    if status == 200:
        assert response.json() == sdk_result(sdk, operation, response.request.post_data_json)


def read_reports(page, team, sdk):
    page.goto(team.endpoint + '/_simulator/console/')
    page.get_by_role('button', name='Services', exact=True).click()
    page.get_by_role('menuitem', name='Service catalog', exact=True).click()
    page.get_by_role('button', name=re.compile('^Catalog service')).click()
    page.get_by_role('option', name=re.compile('^AWS Cost Explorer')).click()
    expect(page.get_by_role('heading', name='Cost Explorer reports')).to_be_visible()

    def select(label, value):
        page.get_by_role('button', name=re.compile('^' + label)).click()
        page.get_by_role('option', name=value, exact=True).click()

    def run(operation, status=200):
        with page.expect_response(lambda r: r.request.headers.get('x-amz-target') == PREFIX + operation) as received:
            page.get_by_role('button', name='Run cost query', exact=True).press('Enter')
        check_wire(received.value, team, sdk, operation, status)
        return received.value.json()

    run('GetCostAndUsage')
    expect(page.get_by_role('cell', name='0.007', exact=True)).to_be_visible()
    expect(page.get_by_role('cell', name='7', exact=True)).to_be_visible()
    select('Group by', 'TAG')
    page.get_by_role('textbox', name='Tag key', exact=True).fill('owner')
    run('GetCostAndUsage')
    expect(page.get_by_text('owner$exercise', exact=True)).to_be_visible()
    select('Cost Explorer operation', 'GetDimensionValues')
    select('Dimension', 'USAGE_TYPE')
    run('GetDimensionValues')
    expect(page.get_by_text('LocalS3CurrentBytes', exact=True)).to_be_visible()
    select('Cost Explorer operation', 'GetTags')
    run('GetTags')
    expect(page.get_by_text('exercise', exact=True)).to_be_visible()
    select('Cost Explorer operation', 'GetCostForecast')
    control = page.get_by_role('textbox', name='Start date (UTC)', exact=True)
    original = control.input_value()
    control.fill('bad-date')
    invalid = run('GetCostForecast', 400)
    expect(page.get_by_text('400: ' + invalid['message'], exact=True)).to_be_visible()
    control.fill(original)
    page.get_by_role('textbox', name='Filter tag key', exact=True).fill('owner')
    page.get_by_role('textbox', name='Filter tag value', exact=True).fill('exercise')
    run('GetCostForecast')
    expect(page.get_by_text('Forecast total 0.005 USD', exact=True)).to_be_visible()
    assert page.evaluate('document.documentElement.scrollWidth <= innerWidth + 1')


def scalar_report(page, team, sdk, period):
    operation = 'GetCostAndUsage'
    url = team.endpoint + '/_simulator/docs/catalog/ce.json'
    with page.expect_response(lambda r: r.url == url) as loaded:
        page.goto(team.endpoint + '/_simulator/docs/catalog.html?api=ce')
    spec = loaded.value.json()['paths']['/']['post']
    example = spec['requestBody']['content'][MEDIA]['examples'][operation]
    page.get_by_role('link', name='post /', exact=True).click()
    page.get_by_test_id('example-picker').click()
    page.get_by_role('option', name=example['summary'], exact=True).click()
    page.get_by_role('button', name='Test Request (post /)', exact=True).click()
    dialog = page.get_by_role('dialog').filter(has=page.get_by_role('button', name='Close Client'))
    request = dialog.get_by_role('region', name='Request: ' + spec['summary'], exact=True)
    if page.viewport_size['width'] > 390:
        request.get_by_role('tab', name='Headers', exact=True).press('Enter')
    row = request.get_by_role('row', name=re.compile('^Include X-Amz-Target in request'))
    row.get_by_role('button', name=re.compile('^AWSInsightsIndexService[.]')).click()
    page.get_by_role('menuitem', name=PREFIX + operation, exact=True).click()
    if page.viewport_size['width'] > 390:
        request.get_by_role('tab', name='Body', exact=True).press('Enter')
    payload = {'TimePeriod': period, 'Granularity': 'DAILY', 'Metrics': ['UnblendedCost', 'UsageQuantity']}
    editor = request.locator('.cm-content[contenteditable=true]:visible')
    editor.click()
    editor.press('ControlOrMeta+a')
    page.keyboard.insert_text(json.dumps(payload))
    with page.expect_response(lambda r: r.request.headers.get('x-amz-target') == PREFIX + operation) as received:
        dialog.get_by_role('button', name=re.compile('^Send post request to ')).click()
    assert received.value.request.post_data_json == payload
    check_wire(received.value, team, sdk, operation)
    body = dialog.locator('.response-section-content-body').filter(has=page.get_by_role('link', name='Download Response Body'))
    expect(body).to_contain_text('0.007')


def main():
    with tempfile.TemporaryDirectory(prefix='ce-reports-') as directory:
        team = Team(directory)
        team.start(FLAGS)
        try:
            period = capture_twice(team)['cePeriod']
            with closing(team.client('ce')) as sdk, sync_playwright() as p:
                browser = p.chromium.launch(executable_path=os.environ.get('CHROMIUM_EXECUTABLE') or p.chromium.executable_path,
                                            chromium_sandbox=True)
                try:
                    for width in (1440, 390):
                        context = browser.new_context(viewport={'width': width, 'height': 980}, service_workers='block')
                        errors, outside = [], []
                        try:
                            def guard(route):
                                if urlsplit(route.request.url).netloc == urlsplit(team.endpoint).netloc:
                                    route.continue_()
                                else:
                                    outside.append(urlsplit(route.request.url).hostname)
                                    route.abort()
                            context.route('**/*', guard)
                            assert context.request.post(team.endpoint + '/_simulator/login', form={'token': team.token},
                                                        max_redirects=0).status == 303
                            page = context.new_page()
                            page.on('pageerror', lambda exc: errors.append(type(exc).__name__))
                            read_reports(page, team, sdk)
                            scalar_report(page, team, sdk, period)
                            assert not outside and not errors
                        finally:
                            context.close()
                finally:
                    browser.close()
            cleanup(team)
        finally:
            team.stop()
    print('Cost Explorer Cloudscape and Scalar matched signed boto3 on both viewports.')


if __name__ == '__main__':
    main()
