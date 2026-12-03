"""Read regional configurations written in the Material console with Google's own GAPIC and Scalar."""
import hashlib
import importlib.metadata
import json
import os
from pathlib import Path
import re
import tempfile
from urllib.parse import urlsplit

from google.auth.credentials import AnonymousCredentials
from google.cloud import licensemanager_v1
from google.cloud.licensemanager_v1.services.license_manager.transports.rest import LicenseManagerRestTransport
from playwright.sync_api import expect, sync_playwright

from gcp_dns_sdk import LocalTeam, started

PREFIX = '/_simulator/providers/gcp/licensemanager'


def client(team):
    class LocalCredential(AnonymousCredentials):
        def before_request(self, session, method, url, headers):
            target = urlsplit(url)
            assert target.scheme == 'http' and target.netloc == f'127.0.0.1:{team.port}'
            assert target.path.startswith(PREFIX+'/v1/') and not target.fragment
            headers['X-Simulator-Token'] = team.token
    transport = LicenseManagerRestTransport(host=team.endpoint+PREFIX,credentials=LocalCredential())
    transport._session.trust_env = False
    return licensemanager_v1.LicenseManagerClient(transport=transport)


def check(team):
    assert importlib.metadata.version('google-cloud-licensemanager') == '0.4.2'
    reports=Path(os.environ['SIMULATOR_REPORTS'])
    reports.mkdir(parents=True,exist_ok=True)
    axe=Path(os.environ['AXE_SCRIPT'])
    assert hashlib.sha256(axe.read_bytes()).hexdigest() == json.loads((axe.parent/'provenance.json').read_bytes())['bundleSha256']
    caps=team.control('GET','/_simulator/v1/capabilities')['gcpLicenseManager']
    parent='projects/'+caps['project']+'/locations/us-central1'
    target=parent+'/configurations/training-office'
    errors,foreign=[],[]
    with client(team) as sdk, sync_playwright() as pw, pw.chromium.launch(executable_path=os.environ['CHROMIUM_EXECUTABLE'],
            chromium_sandbox=True,args=['--proxy-server=http://127.0.0.1:9','--proxy-bypass-list=127.0.0.1',
            '--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1']) as browser:
        with browser.new_context(service_workers='block',viewport={'width':1440,'height':900}) as ctx:
            def guarded(route):
                if urlsplit(route.request.url)[:2] == urlsplit(team.endpoint)[:2]:route.continue_()
                else:foreign.append(urlsplit(route.request.url).netloc);route.abort()
            ctx.route('**/*',guarded)
            assert ctx.request.post(team.endpoint+'/_simulator/login',form={'token':team.token},max_redirects=0).status==303
            page=ctx.new_page()
            page.on('pageerror',lambda e:errors.append(str(e)))
            page.goto(team.endpoint+'/_simulator/console/')
            page.get_by_role('button',name='Google Cloud',exact=True).click()
            page.get_by_role('button',name='Services',exact=True).click()
            page.get_by_role('menuitem',name='License Manager',exact=True).click()
            area=page.get_by_role('region',name='License Manager',exact=True)
            make=area.get_by_role('button',name='Create license configuration',exact=True)
            expect(make).to_be_enabled()
            make.focus();make.press('Enter')
            area.get_by_label('Configuration ID',exact=True).fill('training-office')
            area.get_by_label('Name',exact=True).fill('Training office')
            area.get_by_role('combobox',name=re.compile('^Product')).select_option('office-2021')
            field=area.get_by_label('Number of licenses',exact=True)
            field.fill('3')
            area.get_by_role('checkbox').check()
            area.get_by_role('button',name='Create',exact=True).press('Enter')
            expect(area.get_by_role('status')).to_have_text('Configuration saved.')
            cfg=sdk.get_configuration(name=target,retry=None,timeout=5)
            assert cfg.product == parent+'/products/office-2021' and cfg.current_billing_info.user_count_billing.user_count==3
            make.click()
            area.get_by_label('Configuration ID',exact=True).fill('second-office')
            area.get_by_label('Name',exact=True).fill('Duplicate')
            area.get_by_role('checkbox').check()
            area.get_by_role('button',name='Create',exact=True).click()
            expect(area.get_by_role('alert')).to_contain_text('already configured')
            area.get_by_role('button',name='Cancel',exact=True).click()
            row=area.get_by_role('button',name='Training office',exact=True)
            row.focus();row.press('Enter');field.fill('2')
            area.get_by_role('button',name='Save changes',exact=True).press('Enter')
            expect(area.get_by_role('status')).to_have_text('Configuration saved.')
            cfg=sdk.get_configuration(name=target,retry=None,timeout=5)
            assert cfg.current_billing_info.user_count_billing.user_count==3 and cfg.next_billing_info.user_count_billing.user_count==2
            for width in (1440,390):
                page.set_viewport_size({'width':width,'height':900})
                expect(row).to_be_visible()
                assert page.evaluate('document.documentElement.scrollWidth <= innerWidth + 1')
                page.evaluate(axe.read_text())
                violations=page.evaluate("async () => (await axe.run(document,{runOnly:{type:'tag',values:['wcag2a','wcag2aa','wcag21aa']}})).violations.map(v=>v.id)")
                assert not violations,(width,violations)
                page.screenshot(path=str(reports/f'license-manager-{width}.png'))
            ref=ctx.new_page()
            ref.goto(team.endpoint+'/_simulator/docs/gcp-license-manager.html')
            ref.get_by_role('complementary').get_by_text('ListConfigurations',exact=True).click()
            ref.get_by_role('button',name='Test Request (get /projects/{project}/locations/{location}/configurations)',exact=True).click()
            url=team.endpoint+PREFIX+'/v1/'+parent+'/configurations'
            with ref.expect_response(lambda response:response.request.method=='GET' and response.url.split('?')[0]==url) as sent:
                ref.get_by_role('button',name=re.compile('^Send get request to ')).click()
            response=sent.value
            assert response.status==200 and response.request.header_value('cookie')
            assert [x['name'] for x in response.json()['configurations']]==[target]
            row.click()
            area.get_by_role('button',name='Delete configuration',exact=True).click()
            area.get_by_role('button',name='Confirm deletion',exact=True).press('Enter')
            expect(area.get_by_role('status')).to_have_text('Configuration deleted.')
            assert not list(sdk.list_configurations(parent=parent,retry=None,timeout=5))
            assert not errors and not foreign,(errors,foreign)
    print(json.dumps({'sdk':'google-cloud-licensemanager 0.4.2','console':True,'scalar':True,'widths':[1440,390],
                      'axeViolations':0,'externalBrowserOrigins':0,'cleanup':True}))


if __name__=='__main__':
    with tempfile.TemporaryDirectory(prefix='regional-license-manager-') as directory:
        team=LocalTeam(directory,Path(os.environ['SIMULATOR_BINARY']).resolve(strict=True),extra_args=['--enable-license-manager'])
        with started(team):
            check(team)
