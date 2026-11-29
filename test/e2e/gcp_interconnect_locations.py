"""Check the two published Google location directories in Material, Scalar and the stock SDK."""
import contextlib
import hashlib
import json
import os
from pathlib import Path
import re
import tempfile
from urllib.parse import urlsplit

from playwright.sync_api import expect, sync_playwright
from aws_catalog import Team
from gcp_catalog_fixtures import client
from reflow import assert_reflow

PROJECT = 'tenkacloud-local'
SERVER = '/_simulator/providers/gcp/compute'
API = '/compute/v1/projects/{project}/global/'


def run():
    binary = Path(os.environ['SIMULATOR_BINARY'])
    with binary.open('rb') as stream:
        assert hashlib.file_digest(stream, 'sha256').hexdigest() == os.environ['SIMULATOR_BINARY_SHA256']
    axe = Path(os.environ['AXE_SCRIPT'])
    assert hashlib.sha256(axe.read_bytes()).hexdigest() == json.loads((axe.parent / 'provenance.json').read_text())['bundleSha256']
    reports = Path(os.environ.get('SIMULATOR_REPORTS', 'reports'))
    reports.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory() as work, contextlib.ExitStack() as cleanup:
        team = Team(work)
        cleanup.callback(lambda: team.stop() if team.process else None)
        team.start()
        compute = client(team, {'api':'compute.v1', 'endpoint':SERVER+'/compute/v1/'})
        remote = compute.interconnectRemoteLocations().get(project=PROJECT, interconnectRemoteLocation='aws-eqos1').execute()
        facility = compute.interconnectLocations().get(project=PROJECT, interconnectLocation='kix-zone1-1791').execute()
        assert remote['permittedConnections'][0]['interconnectLocation'] == facility['selfLink']
        with sync_playwright() as pw, pw.chromium.launch(executable_path=os.environ['CHROMIUM_EXECUTABLE'],chromium_sandbox=True) as browser, browser.new_context(viewport={'width':1440,'height':1000}, service_workers='block') as ctx:
            outside = []
            def local(route):
                target = urlsplit(route.request.url)
                if target.scheme == 'http' and target.netloc == urlsplit(team.endpoint).netloc:
                    route.continue_()
                else:
                    outside.append(target.scheme)
                    route.abort()
            ctx.route('**/*', local)
            assert ctx.request.post(team.endpoint+'/_simulator/login', form={'token':team.token}, max_redirects=0).status == 303
            page = ctx.new_page()
            page.goto(team.endpoint+'/_simulator/console/')
            page.get_by_role('button', name='Google Cloud', exact=True).click()
            page.get_by_role('button', name='Services', exact=True).click()
            page.get_by_role('menuitem', name='Service catalog', exact=True).click()
            page.get_by_label('API', exact=True).select_option(label='Compute Engine')
            select = page.get_by_label('Resource type', exact=True)
            select.select_option('interconnectLocations')
            site = page.get_by_role('button', name=facility['name'],exact=True)
            expect(site).to_be_visible()
            site.focus()
            site.press('Enter')
            expect(page.locator('pre.gcp-catalog-json')).to_contain_text(facility['availabilityZone'])
            select.select_option('interconnectRemoteLocations')
            page.get_by_role('button',name=remote['name'],exact=True).click()
            expect(page.get_by_text(remote['remoteService']+' · '+remote['city'],exact=True)).to_be_visible()
            payload = page.get_by_role('region', name='Resource JSON', exact=True)
            payload.focus()
            payload.press('ArrowDown')
            expect(payload).to_be_focused()
            for width in [1440,390]:
                page.set_viewport_size({'width':width,'height':1000})
                assert_reflow(page)
                page.evaluate(axe.read_text())
                violations = page.evaluate("async()=> (await axe.run(document,{runOnly:{type:'tag',values:['wcag2a','wcag2aa','wcag21a','wcag21aa']}})).violations.map(v=>v.id)")
                assert not violations, (width,violations)
                page.screenshot(path=str(reports/f'interconnect-{width}.png'))
            pair = page.get_by_role('button',name=facility['name'],exact=True)
            pair.focus()
            with page.expect_response(lambda r:r.url.endswith('/interconnectLocations/'+facility['name'])) as paired:
                pair.press('Enter')
            assert paired.value.status == 200 and paired.value.json() == facility
            expect(page.get_by_role('heading',name=facility['name'],exact=True)).to_be_visible()
            docs = ctx.new_page()
            docs.goto(team.endpoint+'/_simulator/docs/gcp-catalog.html?api=compute.v1')
            sidebar = docs.get_by_role('complementary',name=re.compile('^Sidebar for Compute Engine'))
            for family,key,expected in [('interconnectRemoteLocations','interconnectRemoteLocation',remote),('interconnectLocations','interconnectLocation',facility)]:
                route = API + family + '/{' + key + '}'
                sidebar.locator('a[href$="'+ '/GET'+route +'"]').click()
                docs.get_by_role('button',name='Test Request (get '+route+')',exact=True).click()
                dialog=docs.get_by_role('dialog').filter(has=docs.get_by_role('button',name='Close Client',exact=True))
                endpoint=team.endpoint+SERVER+route.replace('{project}',PROJECT).replace('{'+key+'}',expected['name'])
                with docs.expect_response(lambda r:r.url==endpoint and r.request.method=='GET') as sent:
                    dialog.get_by_role('button',name=re.compile('^Send get request to ')).click()
                assert sent.value.status==200 and sent.value.json()==expected
                dialog.get_by_role('button',name='Close Client',exact=True).click()
            assert not outside
    print(json.dumps({'dedicatedGet':True,'remoteGet':True,'pairedFacilityRead':True,'scalarBothDefaultGETs':True,'keyboard':True,'reflowAxe':[1440,390],'cleanup':True}))


if __name__ == '__main__':
    run()
