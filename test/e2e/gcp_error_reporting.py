"""Stock Google discovery clients and real Error Reporting Console/Scalar operations."""
import argparse
import hashlib
import importlib.metadata
import json
import os
from pathlib import Path
import re
import tempfile
from urllib.parse import urlsplit

import httplib2
from googleapiclient.discovery import build
from googleapiclient.errors import HttpError
from playwright.sync_api import expect, sync_playwright

from gcp_dns_sdk import LocalTeam, LocalTokenHttp, started
from reflow import assert_reflow

PREFIX = '/_simulator/providers/gcp/'
REFERENCE = '/_simulator/docs/gcp-error-reporting.html'
SCALAR_PATH = '/clouderrorreporting/v1beta1/projects/{project}/events:report'


def client(team, token, project, service):
    root = PREFIX + service + '/'
    path = root + ('v1beta1/projects/' + project if service == 'clouderrorreporting' else 'v2/entries:list')
    http = LocalTokenHttp(httplib2.Http(proxy_info=None, timeout=15), team.port, path, token)
    return build(service, 'v1beta1' if service == 'clouderrorreporting' else 'v2', http=http,
                 static_discovery=True, cache_discovery=False, client_options={'api_endpoint': team.endpoint + root})


def sample(message):
    return {'serviceContext': {'service': 'batch', 'version': '1'}, 'message': message,
            'context': {'reportLocation': {'functionName': 'prepare', 'filePath': 'worker.py', 'lineNumber': 7}}}


def source_logs(team, project):
    name = 'projects/' + project + '/logs/clouderrorreporting.googleapis.com%2Freported_errors'
    return client(team, team.token, project, 'logging').entries().list(body={
        'resourceNames': ['projects/' + project], 'filter': 'logName="' + name + '"',
    }).execute(num_retries=0)['entries']


def browser_flow(team, project, reports):
    binary = Path(os.environ['CHROMIUM_EXECUTABLE']).resolve(strict=True)
    axe = Path(os.environ['AXE_SCRIPT']).resolve(strict=True)
    assert hashlib.sha256(axe.read_bytes()).hexdigest() == json.loads((axe.parent / 'provenance.json').read_text())['bundleSha256']
    reports.mkdir(parents=True, exist_ok=True)
    audit = []
    outside, failures = [], []
    with sync_playwright() as pw, pw.chromium.launch(executable_path=str(binary), chromium_sandbox=True) as browser:
        with browser.new_context(service_workers='block', viewport={'width': 1440, 'height': 1000}) as ctx:
            ctx.set_default_timeout(20_000)

            def guard(route):
                target = urlsplit(route.request.url)
                if target.scheme == 'http' and target.netloc == '127.0.0.1:' + str(team.port):
                    route.continue_()
                else:
                    outside.append(target.scheme)
                    route.abort()

            ctx.route('**/*', guard)
            assert ctx.request.post(team.endpoint + '/_simulator/login', form={'token': team.token}, max_redirects=0).status == 303
            page = ctx.new_page()
            page.on('pageerror', lambda e: failures.append(type(e).__name__))
            page.goto(team.endpoint + '/_simulator/console/')
            page.get_by_role('button', name='Google Cloud', exact=True).click()
            page.get_by_role('button', name='Services', exact=True).click()
            page.get_by_role('menuitem', name='Error Reporting', exact=True).click()
            region = page.get_by_role('region', name='Error Reporting', exact=True)
            for width in (1440, 390):
                page.set_viewport_size({'width':width, 'height':900})
                expect(region.get_by_role('heading', name='Error groups', exact=True)).to_be_visible()
                assert_reflow(page)
                page.evaluate(axe.read_text())
                result = page.evaluate("async () => (await axe.run(document,{runOnly:{type:'tag',values:['wcag2a','wcag2aa','wcag21aa']}})).violations.map(x=>x.id)")
                audit.append({'width':width, 'violations':result})
                assert result == [], audit
                page.screenshot(path=str(reports / f"error-groups-{width}.png"))
            open_group = region.get_by_role('button', name='SDK worker unavailable', exact=True)
            open_group.focus()
            open_group.press('Enter')
            expect(region.get_by_role('heading', name='Error group details')).to_be_visible()
            expect(region.get_by_text('SDK worker unavailable', exact=True)).to_be_visible()
            region.get_by_label('Resolution status').select_option('ACKNOWLEDGED')
            with page.expect_response(lambda response: response.request.method == 'PUT' and '/groups/' in response.url) as saved:
                region.get_by_role('button', name='Save status').press('Enter')
            assert saved.value.status == 200
            expect(region.get_by_role('button', name='Save status')).to_be_disabled()
            owner = client(team,team.token,project,'clouderrorreporting').projects()
            name = 'projects/' + project
            group = owner.groupStats().list(projectName=name).execute()['errorGroupStats'][0]['group']
            assert owner.groups().get(groupName=group['name']).execute()['resolutionStatus']=='ACKNOWLEDGED'
            region.get_by_role('button', name='Back to error groups').click()
            report = page.expect_response(lambda r: r.request.method=='GET' and '/groupStats?' in r.url and r.status==501)
            def fail_group(route):
                route.continue_(url=route.request.url+'&alignment=ALIGNMENT_EQUAL_AT_END')
            # A documented unsupported query exercises the native 501 and UI retry.
            page.route('**/groupStats?*',fail_group)
            with report:
                region.get_by_role('button',name='Refresh').click()
            expect(region.get_by_role('alert')).to_contain_text('Unsupported Error Reporting query option')
            page.unroute('**/groupStats?*',fail_group)
            region.get_by_role('button',name='Refresh').click()
            expect(region.get_by_role('button',name='SDK worker unavailable')).to_be_visible()
            page.set_viewport_size({'width':1440,'height':1000})
            page.goto(team.endpoint + REFERENCE)
            page.get_by_role('complementary',name='Sidebar for Error Reporting').locator(f'a[href="#tag/errors/POST{SCALAR_PATH}"]').click()
            action='Test Request (post '+SCALAR_PATH+')'
            page.get_by_role('button',name=action,exact=True).click()
            path = PREFIX+'clouderrorreporting/v1beta1/'+name+'/events:report'
            with page.expect_response(lambda r: r.request.method=='POST' and r.url.split('?')[0]==team.endpoint+path) as response:
                page.get_by_role('button',name=re.compile('^Send post request to ')).click()
            assert response.value.status==200 and response.value.json()=={}
            assert len(source_logs(team,project))==2
            assert not outside and not failures
    (reports/'gcp-error-reporting-browser.json').write_text(json.dumps({'console':True,'keyboard':True,'scalarSubmit':True,'audit':audit})+'\n')


def run(browser):
    assert importlib.metadata.version('google-api-python-client')=='2.199.0'
    binary=Path(os.environ['SIMULATOR_BINARY']).resolve(strict=True)
    digest=os.environ['SIMULATOR_BINARY_SHA256']
    assert re.fullmatch('[a-f0-9]{64}',digest)
    with binary.open('rb') as f: assert hashlib.file_digest(f,'sha256').hexdigest()==digest
    with tempfile.TemporaryDirectory(prefix='error-reporting-') as temp:
        dirs=[Path(temp)/name for name in ('one','two')]
        for folder in dirs: folder.mkdir()
        team,peer=(LocalTeam(folder,binary) for folder in dirs)
        with started(team), started(peer):
            project=team.control('GET','/_simulator/v1/capabilities')['gcpErrorReporting']['project']
            parent='projects/'+project
            api=client(team,team.token,project,'clouderrorreporting').projects()
            other=client(peer,peer.token,project,'clouderrorreporting').projects()
            assert team.port!=peer.port and team.token!=peer.token
            assert api.events().report(projectName=parent,body=sample('SDK worker unavailable')).execute()=={}
            stats=api.groupStats().list(projectName=parent).execute()['errorGroupStats']
            assert len(stats)==1 and stats[0]['count']=='1'
            g=stats[0]['group']
            event=api.events().list(projectName=parent,groupId=g['groupId']).execute()['errorEvents'][0]
            log,=source_logs(team,project)
            assert log['jsonPayload']['message']==event['message']=='SDK worker unavailable'
            assert log['jsonPayload']['context']==event['context'] and log['timestamp']==event['eventTime']
            assert source_logs(peer,project)==[] and other.groupStats().list(projectName=parent).execute()['errorGroupStats']==[]
            try:
                client(peer,team.token,project,'clouderrorreporting').projects().groupStats().list(projectName=parent).execute()
            except HttpError as e:
                assert e.resp.status==401
            else: raise AssertionError('wrong team token accepted')
            if browser: browser_flow(team,project,Path(os.environ.get('SIMULATOR_REPORTS','reports')))
        with started(team):
            api=client(team,team.token,project,'clouderrorreporting').projects()
            assert api.groups().get(groupName=g['name']).execute()['resolutionStatus']==('ACKNOWLEDGED' if browser else 'OPEN')
            before=source_logs(team,project)
            assert api.deleteEvents(projectName=parent).execute()=={}
            assert api.groupStats().list(projectName=parent).execute()['errorGroupStats']==[]
            assert api.events().list(projectName=parent,groupId=g['groupId']).execute()['errorEvents']==[]
            assert source_logs(team,project)==before and api.groups().get(groupName=g['name']).execute()['groupId']==g['groupId']
    assert not Path(temp).exists()
    print(json.dumps({'nativeSDK':True,'browser':browser,'twoTeams':True,'restart':True,'sourceLogPreserved':True,'cleanup':True,'binarySHA256':digest}))


if __name__=='__main__':
    parser=argparse.ArgumentParser()
    parser.add_argument('--browser',action='store_true')
    run(parser.parse_args().browser)
