"""Round-trip a stored LiveAnalytics measurement through Cloudscape, Scalar and the native SDK."""
import contextlib
import hashlib
import json
import os
from pathlib import Path
import re
import tempfile
from urllib.parse import urlsplit

import boto3
from botocore.session import Session
from playwright.sync_api import expect, sync_playwright
from aws_catalog import Team
from reflow import assert_reflow


def main():
    binary = Path(os.environ['SIMULATOR_BINARY']).resolve(strict=True)
    with binary.open('rb') as file:
        assert hashlib.file_digest(file, 'sha256').hexdigest() == os.environ['SIMULATOR_BINARY_SHA256']
    axe = Path(os.environ['AXE_SCRIPT']).resolve(strict=True)
    assert hashlib.sha256(axe.read_bytes()).hexdigest() == json.loads((axe.parent / 'provenance.json').read_text())['bundleSha256']
    reports = Path(os.environ.get('SIMULATOR_REPORTS', 'reports')).resolve()
    reports.mkdir(exist_ok=True, parents=True)
    local = Session()
    for key, value in [('profile', None), ('config_file', os.devnull), ('credentials_file', os.devnull)]:
        local.get_component('config_store').set_config_variable(key, value)
    boto3.setup_default_session(botocore_session=local)
    with tempfile.TemporaryDirectory(prefix='timestream-browser-') as directory, contextlib.ExitStack() as cleanup:
        team = Team(directory)
        cleanup.callback(lambda: team.stop() if team.process else None)
        team.start()
        ingest=team.client('timestream-write')
        query=team.client('timestream-query')
        ingest.create_database(DatabaseName='measurements')
        cleanup.callback(ingest.delete_database, DatabaseName='measurements')
        ingest.create_table(DatabaseName='measurements', TableName='metrics')
        cleanup.callback(ingest.delete_table, DatabaseName='measurements', TableName='metrics')
        with sync_playwright() as pw, pw.chromium.launch(executable_path=os.environ['CHROMIUM_EXECUTABLE'], chromium_sandbox=True) as browser, browser.new_context(service_workers='block', viewport={'width': 1440, 'height': 1000}) as ctx:
            outside = []
            def local_only(route):
                endpoint = urlsplit(route.request.url)
                if endpoint.scheme == 'http' and endpoint.netloc == urlsplit(team.endpoint).netloc:
                    route.continue_()
                else:
                    outside.append(endpoint.scheme)
                    route.abort()
            ctx.route('**/*', local_only)
            assert ctx.request.post(team.endpoint + '/_simulator/login', form={'token': team.token}, max_redirects=0).status == 303
            page = ctx.new_page()
            page.goto(team.endpoint+'/_simulator/console/')
            page.get_by_role('button', name='Services', exact=True).click()
            page.get_by_role('menuitem', name='Service catalog', exact=True).click()
            page.get_by_role('button', name=re.compile('^Catalog service')).click()
            page.get_by_role('option', name=re.compile('^Amazon Timestream for LiveAnalytics Query')).click()
            page.get_by_role('button', name='Choose a table to query').click()
            page.get_by_role('link',name='metrics',exact=True).click()
            page.get_by_label('Measure name',exact=True).fill('temperature')
            page.get_by_label('Measure value',exact=True).fill('21.5')
            button=page.get_by_role('button',name='Write record',exact=True)
            button.focus()
            with page.expect_response(lambda r:r.request.headers.get('x-amz-target')=='Timestream_20181101.WriteRecords') as written:
                button.press('Enter')
            assert written.value.ok and written.value.json()['RecordsIngested']['Total']==1
            page.get_by_role('button',name='Query records',exact=True).click()
            expect(page.get_by_text('21.5',exact=True)).to_be_visible()
            for width in (1440, 390):
                page.set_viewport_size({'width':width,'height':1000})
                assert_reflow(page)
                page.evaluate(axe.read_text())
                failures=page.evaluate("async()=> (await axe.run(document,{runOnly:{type:'tag',values:['wcag2a','wcag2aa','wcag21a','wcag21aa']}})).violations.map(x=>x.id)")
                assert not failures,(width,failures)
                page.screenshot(path=str(reports/f'timestream-{width}.png'),animations='disabled')
            docs=ctx.new_page()
            docs.goto(team.endpoint+'/_simulator/docs/catalog.html?api=timestream-query')
            docs.get_by_text('Query',exact=True).first.click()
            docs.get_by_role('button',name='Test Request (post /#Query)',exact=True).click()
            dialog=docs.get_by_role('dialog').filter(has=docs.get_by_role('button',name='Close Client',exact=True))
            with docs.expect_response(lambda r:r.request.headers.get('x-amz-target')=='Timestream_20181101.Query') as sent:
                dialog.get_by_role('button',name=re.compile('^Send post request to ')).click()
            response=sent.value
            assert response.ok,(response.status,response.text())
            out=response.json()
            assert out['Rows'][0]['Data'][-1]=={'ScalarValue':'21.5'},out
            served=query.query(QueryString=response.request.post_data_json['QueryString'])
            assert served['ColumnInfo']==out['ColumnInfo'] and served['Rows']==out['Rows']
            assert not outside
    print(json.dumps({'cloudscape_native_write':True,'real_scalar_query':True,'typed_sdk_rows':True,'axe_widths':[1440,390],'cleanup':True}))

if __name__ == '__main__':
    main()
