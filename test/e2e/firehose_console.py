"""Publish actual Firehose records from the two shipped browser surfaces and read real S3 bytes."""
from contextlib import ExitStack
import base64
import json
import os
import re
import tempfile
from urllib.parse import urlsplit

from playwright.sync_api import expect, sync_playwright
from aws_catalog import Team
from firehose_records import FLAGS, STREAM, cleanup, make_inputs, new_stream, objects

TARGET = 'Firehose_20150804.'
MEDIA = 'application/x-amz-json-1.1'


def select(page, label, value):
    page.get_by_role('button', name=re.compile('^' + label)).click()
    page.get_by_role('option', name=re.compile('^' + re.escape(value) + r'(?:\s|$)')).click()


def check(response, team, action):
    assert response.status == 200 and response.url == team.endpoint + '/' and response.request.method == 'POST'
    headers = response.request.all_headers()
    assert headers['x-amz-target'] == TARGET + action and headers['content-type'].split(';')[0] == MEDIA
    assert headers.get('cookie') and not {'x-simulator-token', 'authorization'} & headers.keys()
    return response.json()


def cloudscape(page, team, s3, label, page_end):
    page.goto(team.endpoint + '/_simulator/console/')
    page.get_by_role('button',name='Services',exact=True).click()
    page.get_by_role('menuitem',name='Service catalog',exact=True).click()
    select(page,'Catalog service','Amazon Data Firehose')
    expect(page.get_by_role('link', name=page_end, exact=True)).to_be_visible()
    with page.expect_response(lambda r:r.request.headers.get('x-amz-target') == TARGET+'ListDeliveryStreams') as listed:
        page.get_by_role('button', name='Next page', exact=True).click()
    reply=check(listed.value,team,'ListDeliveryStreams')
    assert listed.value.request.post_data_json['ExclusiveStartDeliveryStreamName']==page_end
    assert reply['DeliveryStreamNames']==[STREAM] and not reply['HasMoreDeliveryStreams']
    page.get_by_role('link', name=STREAM, exact=True).click()
    expect(page.get_by_role('heading',name='Send stream records')).to_be_visible()
    submitted = set()
    for op,control,content,expected in [('PutRecord','Record text',label+'\n日本',(label+'\n日本').encode()),
                           ('PutRecordBatch','Records (one per line)',label+'\nsecond',(label+'second').encode())]:
        if op=='PutRecordBatch': select(page,'Firehose operation',op)
        before=objects(s3)
        page.get_by_role('textbox',name=control,exact=True).fill(content)
        with page.expect_response(lambda r:r.request.headers.get('x-amz-target')==TARGET+op) as recorded:
            page.get_by_role('button',name='Send records',exact=True).press('Enter')
        result=check(recorded.value,team,op)
        ids=[r['RecordId'] for r in result.get('RequestResponses',[result])]
        assert not submitted.intersection(ids) and len(set(ids)) == (2 if op=='PutRecordBatch' else 1)
        submitted.update(ids)
        for record_id in ids: expect(page.get_by_text(record_id,exact=True)).to_be_visible()
        after=objects(s3)
        key,=set(after)-before.keys()
        assert after[key]==expected and all(after[k]==v for k,v in before.items())
    assert page.evaluate('document.documentElement.scrollWidth <= innerWidth + 1')


def scalar(page,team,s3,label):
    url=team.endpoint+'/_simulator/docs/catalog/firehose.json'
    with page.expect_response(lambda r:r.url==url) as loaded:
        page.goto(team.endpoint+'/_simulator/docs/catalog.html?api=firehose')
    spec=loaded.value.json()['paths']['/']['post']
    example=spec['requestBody']['content'][MEDIA]['examples']['PutRecord']
    page.get_by_role('link',name='post /',exact=True).click()
    page.get_by_test_id('example-picker').click()
    page.get_by_role('option',name=example['summary'],exact=True).click()
    page.get_by_role('button',name='Test Request (post /)',exact=True).click()
    dialog=page.get_by_role('dialog').filter(has=page.get_by_role('button',name='Close Client',exact=True))
    request=dialog.get_by_role('region',name='Request: '+spec['summary'],exact=True)
    if page.viewport_size['width']>390:request.get_by_role('tab',name='Headers',exact=True).press('Enter')
    row=request.get_by_role('row',name=re.compile('^Include X-Amz-Target in request'))
    row.get_by_role('button',name=re.compile('^Firehose_20150804[.]')).click()
    page.get_by_role('menuitem',name=TARGET+'PutRecord',exact=True).click()
    if page.viewport_size['width']>390:request.get_by_role('tab',name='Body',exact=True).press('Enter')
    expected=b'\0\xff'+label.encode()
    payload={'DeliveryStreamName':STREAM,'Record':{'Data':base64.b64encode(expected).decode()}}
    editor=request.locator('.cm-content[contenteditable=true]:visible')
    editor.click();editor.press('ControlOrMeta+a');page.keyboard.insert_text(json.dumps(payload))
    before=objects(s3)
    with page.expect_response(lambda r:r.request.headers.get('x-amz-target')==TARGET+'PutRecord') as sent:
        dialog.get_by_role('button',name=re.compile('^Send post request to ')).click()
    result=check(sent.value,team,'PutRecord')
    assert sent.value.request.post_data_json==payload
    panel=dialog.locator('.response-section-content-body').filter(has=page.get_by_role('link',name='Download Response Body'))
    expect(panel).to_contain_text(result['RecordId'])
    after=objects(s3);key,=set(after)-before.keys()
    assert after[key]==expected


def main():
    with tempfile.TemporaryDirectory(prefix='firehose-browser-') as tmp,ExitStack() as stack:
        team=Team(tmp);team.start(FLAGS);stack.callback(team.stop)
        s3,iam,firehose,role=make_inputs(team,stack)
        new_stream(firehose,role,0)
        preceding=['a-page-'+str(i) for i in range(10)]
        for name in reversed(preceding): new_stream(firehose,role,0,name)
        with sync_playwright() as p:
            browser=p.chromium.launch(executable_path=os.environ.get('CHROMIUM_EXECUTABLE') or p.chromium.executable_path,chromium_sandbox=True)
            try:
                for width in (1440,390):
                    ctx=browser.new_context(viewport={'width':width,'height':980},service_workers='block')
                    try:
                        errors,outside=[],[]
                        def guard(route):
                            if urlsplit(route.request.url).netloc==urlsplit(team.endpoint).netloc:route.continue_()
                            else:outside.append(urlsplit(route.request.url).hostname);route.abort()
                        ctx.route('**/*',guard)
                        assert ctx.request.post(team.endpoint+'/_simulator/login',form={'token':team.token},max_redirects=0).status==303
                        page=ctx.new_page();page.on('pageerror',lambda e:errors.append(type(e).__name__))
                        cloudscape(page,team,s3,'console-'+str(width),preceding[-1])
                        scalar(page,team,s3,'reference-'+str(width))
                        assert not errors and not outside
                    finally:ctx.close()
            finally:browser.close()
        cleanup(s3,iam,firehose,[STREAM,*preceding])
    print('Cloudscape and Scalar produced exact Firehose S3 objects at both widths.')


if __name__=='__main__':
    main()
