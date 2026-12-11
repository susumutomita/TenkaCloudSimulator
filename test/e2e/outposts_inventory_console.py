"""Outposts inventory through stock boto3, the Cloudscape console and Scalar.

Run by hand against dist/tenkacloud-simulator with CHROMIUM_EXECUTABLE set
(it is not a CI step). boto3 creates a site and an Outpost; the console's
Outpost inventory panel and the embedded Scalar reference read the same
state through the native ListAssets, ListAssetInstances and ListOutposts
calls, at 1440x960 and at 390x844.
"""
import os
from pathlib import Path
import re
from tempfile import TemporaryDirectory
from urllib.parse import urlsplit

from playwright.sync_api import expect, sync_playwright

from aws_catalog import Team

TITLE = 'AWS Outposts'
REPORTS = Path(os.environ.get('E2E_REPORTS', 'reports/e2e')).resolve()


def console(context, team):
    assert context.request.post(team.endpoint + '/_simulator/login', form={'token': team.token}, max_redirects=0).status == 303
    page = context.new_page()
    page.goto(team.endpoint + '/_simulator/console/')
    page.get_by_role('button', name='Services', exact=True).click()
    page.get_by_role('menuitem', name='Service catalog', exact=True).click()
    page.get_by_role('button', name=re.compile('^Catalog service')).click()
    page.get_by_role('option', name=re.compile('^' + TITLE)).click()
    return page


def check_panel(context, team, outpost, size):
    page = console(context, team)
    page.set_viewport_size(size)
    expect(page.get_by_role('heading', name='Outpost inventory', exact=True)).to_be_visible()
    panel = page
    field = page.get_by_label('Outpost ID or ARN', exact=True)
    field.fill('op-123')
    expect(panel.get_by_text('Use an op- identifier or an Outpost ARN.', exact=True)).to_be_visible()
    field.fill(outpost['OutpostArn'])
    calls = []
    page.on('request', lambda request: calls.append(urlsplit(request.url).path) if '/assets' in request.url or '/assetInstances' in request.url else None)
    panel.get_by_role('button', name='List assets and asset instances', exact=True).click()
    expect(panel.get_by_text('No assets are installed on this Outpost.', exact=True)).to_be_visible()
    expect(panel.get_by_text('No instances run on this Outpost.', exact=True)).to_be_visible()
    expect(panel.get_by_text('(0)', exact=True)).to_have_count(2)
    arn = outpost['OutpostArn'].replace(':', '%3A').replace('/', '%2F')
    assert sorted(calls) == sorted(['/outposts/' + arn + '/assets', '/outposts/' + arn + '/assetInstances']), calls
    # A missing Outpost is reported per list, not shown as an empty inventory.
    field.fill('op-00000000000000000')
    panel.get_by_role('button', name='List assets and asset instances', exact=True).click()
    expect(panel.get_by_text('404: The outpost op-00000000000000000 does not exist.', exact=True)).to_have_count(2)
    expect(panel.get_by_text('(0)', exact=True)).to_have_count(0)
    width = page.evaluate('[document.documentElement.scrollWidth, window.innerWidth]')
    assert width[0] <= width[1], width
    page.screenshot(path=str(REPORTS / f"outposts-inventory-{size['width']}x{size['height']}.png"), full_page=True)
    page.close()


def check_scalar(context, team, outpost):
    page = context.new_page()
    page.goto(team.endpoint + '/_simulator/docs/catalog.html?api=outposts')
    expect(page.get_by_text(TITLE + ' (simulator catalog)', exact=True).first).to_be_visible(timeout=30000)
    page.get_by_text('ListOutposts', exact=True).first.click()
    page.get_by_role('button', name='Test Request (get /outposts)', exact=True).click()
    with page.expect_response(lambda r: urlsplit(r.url).path == '/outposts' and r.request.method == 'GET') as pending:
        page.get_by_role('button', name=re.compile('^Send get request to ')).click()
    response = pending.value
    assert response.status == 200, response.text()
    assert response.request.header_value('x-simulator-service') == 'outposts'
    assert [item['OutpostId'] for item in response.json()['Outposts']] == [outpost['OutpostId']]
    page.get_by_role('button', name='Close Client', exact=True).click()
    page.get_by_text('ListAssets', exact=True).first.click()
    page.get_by_role('button', name='Test Request (get /outposts/{OutpostId}/assets)', exact=True).click()
    # The path variable is a CodeMirror field in the client's Variables table.
    editor = page.locator('tr[id="OutpostId"]').locator('[contenteditable=true]').last
    editor.click()
    page.keyboard.type(outpost['OutpostId'])
    with page.expect_response(lambda r: urlsplit(r.url).path.endswith('/assets') and r.request.method == 'GET') as pending:
        page.get_by_role('button', name=re.compile('^Send get request to ')).click()
    response = pending.value
    assert urlsplit(response.url).path == '/outposts/' + outpost['OutpostId'] + '/assets', response.url
    assert response.status == 200 and response.json() == {'Assets': []}, response.text()
    body = page.locator('.response-section-content-body').filter(has=page.get_by_role('link', name='Download Response Body', exact=True))
    expect(body).to_contain_text('Assets')
    page.screenshot(path=str(REPORTS / 'outposts-scalar-list-assets.png'))
    page.get_by_role('button', name='Close Client', exact=True).click()
    page.close()


def main():
    REPORTS.mkdir(parents=True, exist_ok=True)
    executable = Path(os.environ['CHROMIUM_EXECUTABLE']).resolve(strict=True)
    with TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            sdk = team.client('outposts')
            site = sdk.create_site(Name='console lab')['Site']
            outpost = sdk.create_outpost(Name='console rack', SiteId=site['SiteId'])['Outpost']
            with sync_playwright() as playwright:
                with playwright.chromium.launch(executable_path=str(executable), args=['--proxy-server=http://127.0.0.1:9', '--proxy-bypass-list=127.0.0.1',
                                                '--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1']) as browser:
                    with browser.new_context(service_workers='block') as context:
                        for size in ({'width': 1440, 'height': 960}, {'width': 390, 'height': 844}):
                            check_panel(context, team, outpost, size)
                        check_scalar(context, team, outpost)
            assert sdk.list_assets(OutpostIdentifier=outpost['OutpostId'])['Assets'] == []
            sdk.delete_outpost(OutpostId=outpost['OutpostId'])
            sdk.delete_site(SiteId=site['SiteId'])
        finally:
            team.stop()
    print('outposts inventory console and Scalar passed')


if __name__ == '__main__':
    main()
