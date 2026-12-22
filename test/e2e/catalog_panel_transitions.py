"""Exercise service refusals, sandbox expiry and catalog panel unmounts."""
import os
import re
import shutil
import tempfile
from urllib.parse import urlsplit

from playwright.sync_api import expect, sync_playwright

from aws_catalog import Team


def check_catalog_panel_transitions(page, team, descriptors):
    """Check native service refusals and panel cleanup with a fresh sandbox."""
    def select(model):
        service = next(d for d in descriptors if d['model'] == model)
        label = f"{service['title']} {len(service['operations'])} / {service['officialOperations']} official operations"
        page.get_by_role('button', name=re.compile('^Catalog service')).click()
        page.get_by_role('option', name=label, exact=True).click()

    def heading(name):
        return page.get_by_role('heading', name=name, exact=True)

    select('iot')
    expect(heading('IoT certificates')).to_be_visible()
    select('managedblockchain')
    expect(heading('Fabric networks')).to_be_visible()
    expect(heading('IoT certificates')).to_have_count(0)
    with page.expect_response(lambda r: r.url == team.endpoint + '/accounts') as response:
        select('securityhub')
    denied = response.value
    assert denied.request.method == 'GET' and denied.status == 401
    assert denied.headers['x-amzn-errortype'].split(':')[0] == 'InvalidAccessException'
    expect(page.get_by_text('Security Hub is not enabled in this Region', exact=True)).to_be_visible()
    expect(page.get_by_role('button', name='Enable Security Hub with the default standards', exact=True)).to_be_enabled()
    expect(heading('Fabric networks')).to_have_count(0)
    expect(page.get_by_label('Access token', exact=True)).to_have_count(0)

    select('application-autoscaling')
    expect(page.get_by_label('DynamoDB table name', exact=True)).to_be_visible()
    # Sign out of the sandbox in this browser while the catalog remains mounted.
    assert page.evaluate("async () => (await fetch('/_simulator/logout', {method: 'POST', credentials: 'same-origin'})).status") == 204
    with page.expect_response(lambda r: r.url == team.endpoint + '/_simulator/v1/capabilities' and r.status == 401):
        select('securityhub')
    expect(page.get_by_label('Access token', exact=True)).to_be_visible()


def run():
    with tempfile.TemporaryDirectory(prefix='catalog-panels-') as directory:
        team = Team(directory)
        team.start()
        try:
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
                check_catalog_panel_transitions(page, team, descriptors)
                assert not outside and not errors, (outside, errors)
        finally:
            team.stop()


if __name__ == '__main__':
    run()
