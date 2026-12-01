import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import test from 'node:test';
import {renderSESTemplatePreview,sesPreviewBody,sesPreviewFailure,sesPreviewSelection} from '../src/ses-template-preview.mjs';

const template = 'Welcome.v1', region = 'us-west-2';
const resource = {kind:'emailTemplate',nameWire:'TemplateName',operations:{
  list:{name:'ListEmailTemplates',method:'GET',uri:'/v2/email/templates',items:'TemplatesMetadata',itemName:'TemplateName'},
  read:{name:'GetEmailTemplate',method:'GET',uri:'/v2/email/templates/{TemplateName}',lookup:'TemplateName'},
}};
const pinned = JSON.parse(readFileSync(new URL('../../../internal/aws/catalog/models/sesv2.json',import.meta.url),'utf8'));
const service = {model:'sesv2',serviceId:'SESv2',protocol:'rest-json',apiVersion:'2019-09-27',iamPrefix:'ses',signingName:'ses',
  source:{sha256:'5a78307a831baa7f46132735d4b6eb56b10792a1596d342dfbe6586fca668f84'},
  resources:[resource],operations:['ListEmailTemplates','GetEmailTemplate','TestRenderEmailTemplate']};
const capabilities = {regions:['us-east-1',region],services:{catalog:{descriptors:'/_simulator/v1/catalog/aws',
  services:[{model:'sesv2',serviceId:'SESv2',protocol:'rest-json'}]}}};
const normal = {authenticationRequired:true,capabilities,service,resource,region,
  selected:{TemplateName:template},detail:{TemplateName:template,TemplateContent:{Text:'Hello {{name}}'}}};
const mime = 'Subject: =?UTF-8?B?SGVsbG8=?=\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: base64\r\n\r\nSGVsbG8=\r\n';
const current = () => new AbortController().signal;
const code = expected => error => sesPreviewFailure(error) === expected && !error.message.includes('sensitive fixture');
const response = (value, status=200, type='application/json') =>
  new Response(JSON.stringify(value),{status,headers:{'Content-Type':type}});

test('native preview stays under its exact existing template, descriptor and authorized console scope', () => {
  assert.deepEqual(sesPreviewSelection(normal),{template,region});
  const hyphen='-welcome';
  assert.deepEqual(sesPreviewSelection({...normal,selected:{TemplateName:hyphen},detail:{...normal.detail,TemplateName:hyphen}}),{template:hyphen,region});
  for (const override of [
    {authenticationRequired:false},{capabilities:{...capabilities,consoleScope:{region}}},
    {capabilities:{...capabilities,regions:region}},{region:'eu-west-1'},
    {service:{...service,operations:['ListEmailTemplates','GetEmailTemplate','SendEmail']}},
    {service:{...service,source:{sha256:'other'}}},{service:{...service,global:true}},{service:{...service,resources:{}}},
    {resource:{...resource,kind:'contactList'}},
    {detail:{...normal.detail,TemplateName:'Replacement'}},{detail:{TemplateName:template}},
    ...['.','..','../another','other/route','a%2Fb','a?operation','a#fragment','', 'good\n'].map(TemplateName=>({
      selected:{TemplateName},detail:{...normal.detail,TemplateName},
    })),
  ]) assert.equal(sesPreviewSelection({...normal,...override}),null);
});

test('one Preview sends the pinned native Rest JSON operation and returns the actual MIME string', async () => {
  const official = pinned.operations.TestRenderEmailTemplate;
  assert.deepEqual(official.http,{method:'POST',requestUri:'/v2/email/templates/{TemplateName}/render'});
  const data = '{ "name": "Aki" }';
  const signal = current();
  let requests=0;
  const request=async (path,options)=>{
    requests++;
    assert.equal(path,official.http.requestUri.replace('{TemplateName}',template));
    assert.deepEqual(options,{
      method:'POST',signal,mode:'same-origin',credentials:'same-origin',redirect:'error',
      headers:{'Content-Type':'application/json','X-Simulator-Service':'ses','X-Simulator-Region':region},
      body:JSON.stringify({TemplateData:data}),
    });
    return response({RenderedTemplate:mime});
  };
  assert.equal(await renderSESTemplatePreview({request,selection:sesPreviewSelection(normal),data,signal}),mime);
  assert.equal(requests,1);
});

test('flat values stay verbatim so the native service detects duplicate keys and unsupported content', () => {
  const raw = '{ "name": "Aki", "name": "Kaz" }';
  assert.equal(JSON.parse(sesPreviewBody(raw)).TemplateData,raw);
  for (const value of ['','[]','null','{"n":42}','{"n":null}','{"n":{}}','{"n":[]}', '"string"', '{"n":"'+ '界'.repeat(90000)+'"}']) {
    assert.throws(()=>sesPreviewBody(value),code('invalid-data'));
  }
  assert.deepEqual(JSON.parse(sesPreviewBody('{}')),{TemplateData:'{}'});
});

test('service failures and malformed receipts never appear as a successful preview or disclose the raw error', async () => {
  const ask = async value => renderSESTemplatePreview({request:async()=>value,selection:sesPreviewSelection(normal),data:'{}',signal:current()});
  for (const [status,expected] of [[400,'invalid-preview'],[401,'denied'],[403,'denied'],[404,'missing'],[429,'busy'],[500,'unavailable']]) {
    await assert.rejects(ask(response({message:'sensitive fixture'},status)),code(expected));
  }
  for (const invalid of [{MessageId:'not-a-preview'}, {RenderedTemplate:''}, {RenderedTemplate:mime,MessageId:'unrelated'},
    {RenderedTemplate:'no MIME header'}, {RenderedTemplate:mime+'x'.repeat(256*1024)}]) {
    await assert.rejects(ask(response(invalid)),code('unavailable'));
  }
  await assert.rejects(ask(response({RenderedTemplate:mime},200,'text/html')),code('unavailable'));
});

test('retired preview cannot return a later native response', async () => {
  const controller = new AbortController();
  let delivered;
  const result = renderSESTemplatePreview({request:()=>new Promise(resolve=>{delivered=resolve;}),
    selection:sesPreviewSelection(normal),data:'{}',signal:controller.signal});
  controller.abort();
  delivered(response({RenderedTemplate:mime}));
  await assert.rejects(result,{name:'AbortError'});
});
