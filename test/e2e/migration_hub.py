"""Read native S3 inventory through Discovery, Cloudscape, Migration Hub, Scalar and boto3."""
import json
import os
import re
import tempfile
from urllib.parse import urlsplit

from playwright.sync_api import expect, sync_playwright
from aws_catalog import Team


def choose(page,label,option):
    page.get_by_role('button',name=re.compile('^'+re.escape(label))).click()
    page.get_by_role('option',name=re.compile('^'+re.escape(option))).click()


def scalar_status(context,team,application):
    with context.new_page() as page:
        target='AWSMigrationHub.DescribeApplicationState'
        with page.expect_response(lambda res: res.url==team.endpoint+'/_simulator/docs/catalog/mgh.json') as response:
            page.goto(team.endpoint+'/_simulator/docs/catalog.html?api=mgh')
        summary=response.value.json()['paths']['/']['post']['summary']
        page.get_by_role('link',name='post /',exact=True).click()
        page.get_by_test_id('example-picker').click()
        page.get_by_role('option',name='X-Amz-Target: '+target,exact=True).click()
        page.get_by_role('button',name='Test Request (post /)',exact=True).click()
        dialog=page.get_by_role('dialog').filter(has=page.get_by_role('button',name='Close Client',exact=True))
        request=dialog.get_by_role('region',name='Request: '+summary,exact=True)
        request.get_by_role('tab',name='Headers',exact=True).press('Enter')
        row=request.get_by_role('row',name=re.compile('^Include X-Amz-Target in request'))
        row.get_by_role('button',name=re.compile('^AWSMigrationHub')).click()
        page.get_by_role('menuitem',name=target,exact=True).click()
        expect(row.get_by_role('checkbox')).to_be_checked()
        request.get_by_role('tab',name='Body',exact=True).press('Enter')
        editor=request.locator('.cm-content[contenteditable=true]:visible')
        editor.click();editor.press('ControlOrMeta+a')
        payload={'ApplicationId':application}
        page.keyboard.insert_text(json.dumps(payload))
        with page.expect_response(lambda res:res.url==team.endpoint+'/' and res.request.header_value('x-amz-target')==target) as sent:
            dialog.get_by_role('button',name=re.compile('^Send post request to ')).click()
        result=sent.value
        assert result.status==200 and result.request.post_data_json==payload and result.json()['ApplicationStatus']=='COMPLETED'


def main():
    with tempfile.TemporaryDirectory() as directory,sync_playwright() as pw:
        team=Team(directory);team.start()
        try:
            s3,ads,mgh=[team.client(name) for name in ('s3','discovery','mgh')]
            s3.meta.config.response_checksum_validation='when_required'
            csv=b'ExternalId,HostName,Applications\nsource-1,ledger.example,Ledger\n'
            bucket='migration-ui-inventory'
            s3.create_bucket(Bucket=bucket);s3.put_object(Bucket=bucket,Key='servers.csv',Body=csv)
            stream='UI stream';task={'ProgressUpdateStream':stream,'MigrationTaskName':'Ledger relocation'}
            mgh.create_progress_update_stream(ProgressUpdateStreamName=stream);mgh.import_migration_task(**task)
            with pw.chromium.launch(chromium_sandbox=True,executable_path=os.environ.get('CHROMIUM_EXECUTABLE')) as browser:
                ctx=browser.new_context(service_workers='block',viewport={'width':1440,'height':960})
                outside,errors=[],[]
                def guard(route):
                    u=urlsplit(route.request.url)
                    if u.scheme=='http' and u.netloc==urlsplit(team.endpoint).netloc:
                        route.continue_()
                    else:
                        outside.append(u.hostname);route.abort()
                ctx.route('**/*',guard)
                assert ctx.request.post(team.endpoint+'/_simulator/login',form={'token':team.token},max_redirects=0).status==303
                page=ctx.new_page();page.on('pageerror',lambda error:errors.append(str(error)))
                page.goto(team.endpoint+'/_simulator/console/#/catalog')
                choose(page,'Catalog service','AWS Application Discovery Service')
                page.get_by_label('Import name',exact=True).fill('Ledger inventory')
                page.get_by_label('S3 CSV URL',exact=True).fill('s3://'+bucket+'/servers.csv')
                page.get_by_role('button',name='Import inventory',exact=True).click()
                expect(page.get_by_text('IMPORT_COMPLETE',exact=True)).to_be_visible()
                receipt=ads.describe_import_tasks()['tasks'][0]['importTaskId']
                application=ads.list_configurations(configurationType='APPLICATION')['configurations'][0]['application.configurationId']
                server=ads.list_configurations(configurationType='SERVER')['configurations'][0]['server.configurationId']
                choose(page,'Catalog service','AWS Migration Hub')
                choose(page,'Imported application','Ledger')
                expect(page.get_by_text('NOT_STARTED',exact=True).first).to_be_visible()
                choose(page,'Application status','COMPLETED')
                page.get_by_role('button',name='Report application status',exact=True).click()
                choose(page,'Migration task','Ledger relocation')
                page.get_by_label('Progress percent',exact=True).fill('45')
                page.get_by_role('button',name='Report task progress',exact=True).click()
                expect(page.get_by_role('cell',name='45',exact=True)).to_be_visible()
                choose(page,'Discovered server','ledger.example')
                page.get_by_role('button',name='Associate server',exact=True).click()
                expect(page.get_by_role('button',name='Remove server association',exact=True)).to_be_visible()
                assert mgh.list_migration_tasks(ResourceName=server)['MigrationTaskSummaryList'][0]['ProgressPercent']==45
                assert mgh.describe_application_state(ApplicationId=application)['ApplicationStatus']=='COMPLETED'
                page.set_viewport_size({'width':390,'height':844})
                expect(page.get_by_role('cell',name='45',exact=True)).to_be_visible()
                assert page.locator('html').evaluate('el=>el.scrollWidth<=window.innerWidth+1')
                scalar_status(ctx,team,application)
                choose(page,'Catalog service','AWS Application Discovery Service')
                page.get_by_role('button',name='Delete import data',exact=True).click()
                page.get_by_role('dialog').get_by_role('button',name='Delete',exact=True).click()
                expect(page.get_by_text('No inventory imports',exact=True)).to_be_visible()
                assert not ads.describe_import_tasks(filters=[{'name':'IMPORT_TASK_ID','values':[receipt]}])['tasks']
                assert not mgh.list_discovered_resources(**task)['DiscoveredResourceList']
                assert mgh.list_migration_task_updates(**task)['MigrationTaskUpdateList'][0]['MigrationTaskState']['ProgressPercent']==45
                assert s3.get_object(Bucket=bucket,Key='servers.csv')['Body'].read()==csv
                assert not outside and not errors,(outside,errors)
                ctx.close()
            mgh.delete_progress_update_stream(ProgressUpdateStreamName=stream)
            s3.delete_object(Bucket=bucket,Key='servers.csv');s3.delete_bucket(Bucket=bucket)
            assert not mgh.list_migration_tasks()['MigrationTaskSummaryList']
        finally:
            team.stop()
    print('Actual Cloudscape import, reports, task association and deletion, Scalar saved state, SDK and cleanup passed.')


if __name__=='__main__':
    main()
