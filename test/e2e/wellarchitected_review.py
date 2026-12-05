"""Exercise the real Cloudscape and Scalar views of a local custom lens review."""
import json
import os
from pathlib import Path
import re
import tempfile
from urllib.parse import urlsplit

from playwright.sync_api import expect, sync_playwright
from aws_catalog import Team


def choose(page, label, option):
    page.get_by_role('button', name=re.compile('^' + re.escape(label))).click()
    page.get_by_role('option', name=re.compile('^' + re.escape(option))).click()


def main():
    fixture = json.loads(Path(__file__).with_name('catalog_fixtures').joinpath('wellarchitected.json').read_text())
    document = next(s['args']['JSONString'] for s in fixture['steps'] if s['op'] == 'import_lens')
    with tempfile.TemporaryDirectory() as directory, sync_playwright() as pw:
        team = Team(directory)
        team.start()
        try:
            sdk = team.client('wellarchitected')
            workload = sdk.create_workload(WorkloadName='Routine inspection', Description='Team routine',
                Lenses=['wellarchitected'], Environment='PREPRODUCTION', AwsRegions=['us-east-1'])['WorkloadId']
            with pw.chromium.launch(chromium_sandbox=True, executable_path=os.environ.get('CHROMIUM_EXECUTABLE')) as browser:
                ctx = browser.new_context(service_workers='block', viewport={'width':1440, 'height':960})
                outside, errors = [], []
                def guard(route):
                    parts = urlsplit(route.request.url)
                    if parts.scheme == 'http' and parts.netloc == urlsplit(team.endpoint).netloc:
                        route.continue_()
                    else:
                        outside.append(parts.hostname)
                        route.abort()
                ctx.route('**/*', guard)
                assert ctx.request.post(team.endpoint+'/_simulator/login', form={'token':team.token}, max_redirects=0).status==303
                page=ctx.new_page()
                page.on('pageerror', lambda error: errors.append(str(error)))
                page.goto(team.endpoint+'/_simulator/console/#/catalog')
                choose(page,'Catalog service','AWS Well-Architected Tool')
                page.get_by_role('tab',name=re.compile('custom lens',re.I)).click()
                page.get_by_label('Custom lens JSON').fill(document)
                page.get_by_role('button',name='Import custom lens',exact=True).click()
                page.get_by_label('Version name').fill('v1.0')
                page.get_by_role('button',name='Publish lens',exact=True).click()
                expect(page.get_by_text('v1.0',exact=True).first).to_be_visible()
                [lens]=sdk.list_lenses(LensStatus='PUBLISHED')['LensSummaries']
                arn=lens['LensArn']
                page.get_by_role('tab',name='Workloads',exact=True).click()
                page.get_by_role('link',name='Routine inspection',exact=True).click()
                page.get_by_label('Published custom lens ARN').fill(arn)
                page.get_by_role('button',name='Attach lens',exact=True).click()
                page.get_by_role('checkbox',name='None of these').check()
                page.get_by_label('Answer notes').fill('Original audit')
                page.get_by_role('button',name='Save answer',exact=True).click()
                base={'WorkloadId':workload,'LensAlias':arn,'QuestionId':'inspections'}
                expect(page.get_by_text('HIGH',exact=True).first).to_be_visible()
                assert sdk.get_answer(**base)['Answer']['Risk']=='HIGH'
                page.get_by_label('Milestone name').fill('First inspection')
                page.get_by_role('button',name='Record milestone',exact=True).click()
                expect(page.get_by_role('button',name='Save answer',exact=True)).to_have_count(0)
                expect(page.get_by_label('Answer notes')).to_have_value('Original audit')
                choose(page,'Review point','Current answers')
                page.get_by_role('checkbox',name='Documented schedule').check()
                page.get_by_role('checkbox',name='Recorded checks').check()
                page.get_by_label('Answer notes').fill('Current audit')
                page.get_by_role('button',name='Save answer',exact=True).click()
                expect(page.get_by_text('NONE',exact=True).first).to_be_visible()
                assert sdk.get_answer(**base)['Answer']['Notes']=='Current audit'
                assert sdk.get_answer(**base,MilestoneNumber=1)['Answer']['Notes']=='Original audit'
                page.get_by_role('button',name='Detach lens',exact=True).click()
                dialog=page.get_by_role('dialog',name='Detach custom lens')
                expect(dialog.get_by_text(re.compile('Reattaching it restores'))).to_be_visible()
                dialog.get_by_role('button',name='Detach',exact=True).click()
                expect(page.get_by_label('Answer notes')).to_have_count(0)
                page.get_by_label('Published custom lens ARN').fill(arn)
                page.get_by_role('button',name='Attach lens',exact=True).click()
                expect(page.get_by_label('Answer notes')).to_have_value('Current audit')
                page.set_viewport_size({'width':390,'height':844})
                choose(page,'Review point','First inspection')
                expect(page.get_by_label('Answer notes')).to_have_value('Original audit')
                expect(page.get_by_role('checkbox',name='None of these')).to_be_checked()
                expect(page.get_by_role('button',name='Save answer',exact=True)).to_have_count(0)
                assert page.locator('html').evaluate('el=>el.scrollWidth<=window.innerWidth+1')
                reference=ctx.new_page()
                reference.goto(team.endpoint+'/_simulator/docs/catalog.html?api=wellarchitected')
                reference.get_by_text('ListLenses',exact=True).first.click()
                reference.get_by_role('button',name='Test Request (get /lenses)',exact=True).click()
                with reference.expect_response(lambda r:urlsplit(r.url).path=='/lenses' and r.request.method=='GET') as response:
                    reference.get_by_role('button',name=re.compile('^Send get request to ')).click()
                pending=response.value
                assert pending.status==200, (pending.status,pending.headers.get('content-type',''),urlsplit(pending.url).query)
                assert pending.request.header_value('x-simulator-service')=='wellarchitected'
                data=pending.json()
                assert pending.status==200 and any(l['LensArn']==arn and l['LensVersion']=='v1.0' for l in data.get('LensSummaries',[])), (pending.status,urlsplit(pending.url).path,urlsplit(pending.url).query,data)
                assert not outside and not errors
                ctx.close()
            sdk.delete_workload(WorkloadId=workload)
            sdk.delete_lens(LensAlias=arn,LensStatus='ALL')
            assert not sdk.list_lenses()['LensSummaries'] and not sdk.list_workloads()['WorkloadSummaries']
        finally:
            team.stop()
    print('Custom lens import and publication, two answer saves, immutable milestone, actual Scalar Send, SDK readback and cleanup passed.')


if __name__=='__main__':
    main()
