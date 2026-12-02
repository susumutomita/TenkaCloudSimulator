"""Write to the same Kinesis shard through the shipped console and Scalar, then read its real bytes."""
import base64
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
    with tempfile.TemporaryDirectory(prefix='kinesis-browser-') as directory, contextlib.ExitStack() as cleanup:
        team = Team(directory)
        cleanup.callback(lambda: team.stop() if team.process else None)
        team.start()
        sdk = team.client('kinesis')
        name = 'example-stream'
        sdk.create_stream(StreamName=name, ShardCount=1)
        cleanup.callback(lambda: sdk.delete_stream(StreamName=name))
        payload = bytes([0, 255, 6, 93])
        encoded = base64.b64encode(payload).decode('ascii')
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
            page.goto(team.endpoint+'/_simulator/console/#/kinesis?region=us-east-1')
            page.get_by_role('button', name='View stream configuration: '+name, exact=True).click()
            page.get_by_label('Partition key', exact=True).fill('console-key')
            page.get_by_label('Record data (base64)', exact=True).fill(encoded)
            write = page.get_by_role('button', name='Put record', exact=True)
            write.focus()
            with page.expect_response(lambda r: r.request.headers.get('x-amz-target','').endswith('.PutRecord')) as result:
                write.press('Enter')
            assert result.value.ok
            receipt = result.value.json()
            expect(page.get_by_text(re.compile('Record written '+receipt['SequenceNumber']))).to_be_visible()
            page.get_by_role('button', name='Load shards', exact=True).click()
            page.get_by_role('button', name='Read from oldest', exact=True).click()
            table = page.get_by_role('table', name='Records in shard')
            expect(table.get_by_text(encoded, exact=True)).to_be_visible()
            expect(table.get_by_text('console-key', exact=True)).to_be_visible()
            for width in (1440, 390):
                page.set_viewport_size({'width':width,'height':1000})
                assert_reflow(page)
                page.evaluate(axe.read_text())
                failures=page.evaluate("async()=> (await axe.run(document,{runOnly:{type:'tag',values:['wcag2a','wcag2aa','wcag21a','wcag21aa']}})).violations.map(x=>x.id)")
                assert not failures,(width,failures)
                page.screenshot(path=str(reports/f'kinesis-data-{width}.png'),animations='disabled')
            docs=ctx.new_page()
            docs.goto(team.endpoint+'/_simulator/docs/catalog.html?api=kinesis')
            docs.get_by_text('PutRecord', exact=True).first.click()
            docs.get_by_role('button',name='Test Request (post /#PutRecord)',exact=True).click()
            dialog=docs.get_by_role('dialog').filter(has=docs.get_by_role('button',name='Close Client',exact=True))
            with docs.expect_response(lambda r:r.request.headers.get('x-amz-target','').endswith('.PutRecord')) as capture:
                dialog.get_by_role('button',name=re.compile('^Send post request to ')).click()
            second=capture.value
            assert second.request.post_data_json=={'StreamName':name,'PartitionKey':'example','Data':'c2NhbGFy'}
            assert second.ok,(second.status,second.text())
            page.get_by_role('button',name='Read next records',exact=True).click()
            expect(table.get_by_text('c2NhbGFy',exact=True)).to_be_visible()
            it=sdk.get_shard_iterator(StreamName=name,ShardId=receipt['ShardId'],ShardIteratorType='TRIM_HORIZON')['ShardIterator']
            observed=sdk.get_records(ShardIterator=it)['Records']
            assert [(r['SequenceNumber'],r['Data']) for r in observed]==[(receipt['SequenceNumber'],payload),(second.json()['SequenceNumber'],b'scalar')]
            page.set_viewport_size({'width':1440,'height':1000})
            page.goto(team.endpoint+'/_simulator/console/')
            page.get_by_role('button', name='Services', exact=True).click()
            page.get_by_role('menuitem', name='Service catalog', exact=True).click()
            page.get_by_role('button', name=re.compile('^Catalog service')).click()
            page.get_by_role('option', name=re.compile('^Amazon Kinesis Data Streams')).click()
            page.get_by_role('link', name=name, exact=True).click()
            page.get_by_role('button',name='Load shards',exact=True).click()
            page.get_by_role('button',name='Read from oldest',exact=True).click()
            expect(page.get_by_role('table',name='Records in shard').get_by_text(encoded,exact=True)).to_be_visible()
            assert not outside
    print(json.dumps({'console_binary_put':True,'regional_console_binary_put':True,'generic_catalog_readback':True,'scalar_put':True,'ordered_sdk_readback':True,'axe_widths':[1440,390],'cleanup':True}))

if __name__ == '__main__':
    main()
