import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import test from 'node:test';
import {AMPLIFY_APPS_PRODUCT,amplifyAppsAlias,amplifyAppsAvailable,amplifyAppsClient,amplifyAppsDescriptor,
  amplifyAppsHref,amplifyAppsRoute} from '../src/amplify-apps.mjs';

const pinned = JSON.parse(readFileSync(new URL('../../../internal/aws/catalog/models/amplify.json',import.meta.url),'utf8'));
const selection = JSON.parse(readFileSync(new URL('../../../internal/aws/catalog/selection.json',import.meta.url),'utf8'));
const owner='simulator-admin', east='us-east-1', west='us-west-2', origin='http://127.0.0.1:9000',
  descriptorPath='/_simulator/v1/catalog/aws', account='000000000000';
const summary={model:'amplify',title:'AWS Amplify',serviceId:'Amplify',protocol:'rest-json',operations:selection.amplify.length};
const capabilities={regions:[east,west],identitySelection:true,principal:'',
  services:{catalog:{descriptors:descriptorPath,services:[summary]}}};
function descriptor() {
  return {services:[{...summary,...pinned.metadata,account,iamPrefix:'amplify',operations:selection.amplify,
    source:pinned.source,resources:[{kind:'app',nameWire:'name',idWire:'appId',arnWire:'appArn',limit:25,operations:{
      list:{name:'ListApps', method:'GET',uri:'/apps', items:'apps',inputToken:'nextToken',outputToken:'nextToken',
        itemId:'appId',itemName:'name',itemArn:'appArn',members:[
          {name:'maxResults',location:'querystring',locationName:'maxResults',type:'integer',min:0,max:100},
          {name:'nextToken',location:'querystring',locationName:'nextToken',type:'string',max:2000}
        ]},
      read:{name:'GetApp',method:'GET',uri:'/apps/{appId}',lookup:'appId',lookupKey:'id',wrapper:'app',members:[
        {name:'appId',location:'uri',locationName:'appId',type:'string',required:true,min:1,max:20,pattern:'d[a-z0-9]+'}
      ]}
    }}]}]};
}
const raw = (id,overrides={}) => ({appId:id,appArn:`arn:aws:amplify:${west}:${account}:apps/${id}`,name:'site '+id,platform:'WEB',
  createTime:1720000000,updateTime:1720000001,enableBranchAutoBuild:false,
  environmentVariables:{UNNEEDED:'never projected'},basicAuthCredentials:'never projected', ...overrides});
const json = (body,status=200) => Response.json(body,{status});
function client(request,options={}) {
  return amplifyAppsClient({request,capabilities,authenticationRequired:true,region:west,principal:owner,origin,...options});
}
const failure = kind => error => error.kind === kind;

test('one Amplify product uses a canonical regional bookmark without swallowing other services', () => {
  assert.deepEqual(AMPLIFY_APPS_PRODUCT,{id:'amplify',label:'AWS Amplify',category:'frontend'});
  for (const phrase of ['Amplify','AWS Amplify','Ａｍｐｌｉｆｙ','アンプリファイ','amplify hosting']) assert(amplifyAppsAlias(phrase));
  assert(!amplifyAppsAlias('amplify builds'));
  assert.equal(amplifyAppsHref(west),'#/amplify?region='+west);
  assert.deepEqual(amplifyAppsRoute(amplifyAppsHref(west)),{region:west});
  for (const hash of ['#/amplify','#/amplify/x','#/amplify?region=x','#/amplify?region='+west+'&region='+east,
    '#/amplify?service=ec2&region='+west,'#/amplify?region=%75s-west-2']) assert.equal(amplifyAppsRoute(hash),null);
  for (const hash of ['#/catalog?service=amplify','#/amplify-unsupported','#/kinesis?region='+west]) assert.equal(amplifyAppsRoute(hash),undefined);
});

test('isolated local authenticated owner only; no capabilities or operation are inferred', () => {
  const allowed=(caps=capabilities,auth=true,region=west,principal=owner,site=origin)=>amplifyAppsAvailable(caps,auth,region,principal,site);
  assert(allowed());
  assert(allowed({...capabilities,principal:owner},true,west,owner,'https://[::1]:8765'));
  assert(!allowed(capabilities,false));
  assert(!allowed(capabilities,true,'ap-northeast-1'));
  assert(!allowed(capabilities,true,west,'learner'));
  assert(!allowed({...capabilities,principal:'learner'}));
  assert(!allowed({...capabilities,consoleScope:{region:west}}));
  assert(!allowed({...capabilities,identitySelection:false}));
  assert(!allowed(capabilities,true,west,owner,'https://127.0.0.1.example.test:9000'));
  assert(!allowed(capabilities,true,west,owner,'http://localhost:9000'));
  for (const services of [[summary,summary],[{...summary,protocol:'query'}],[{...summary,operations:1}],[{...summary,model:'amplify-other'}]])
    assert(!allowed({...capabilities,services:{catalog:{descriptors:descriptorPath,services}}}));
});

test('pinned native descriptor admits only the exact advertised ListApps and GetApp', async () => {
  assert.equal(pinned.operations.ListApps.http.requestUri,'/apps');
  assert.equal(pinned.operations.GetApp.http.requestUri,'/apps/{appId}');
  assert.deepEqual(amplifyAppsDescriptor(descriptor(),capabilities),{account});
  for (const mutate of [
    d=>d.services.push(d.services[0]),
    d=>d.services[0].resources.push(d.services[0].resources[0]),
    d=>d.services[0].source={...d.services[0].source,sha256:'unrelated'},
    d=>{d.services[0].operations=d.services[0].operations.map(op=>op==='GetApp'?'GetBranch':op);},
    d=>{d.services[0].resources[0].operations.list.uri='/branches';},
    d=>{d.services[0].resources[0].operations.read.method='POST';},
    d=>{d.services[0].resources[0].operations.read.lookupKey='name';},
    d=>{d.services[0].resources[0].limit=26;},
    d=>{d.services[0].account='00000000000\n';},
  ]) {
    const d=descriptor(); mutate(d);
    assert.equal(amplifyAppsDescriptor(d,capabilities),null);
  }
  const calls=[];
  await assert.rejects(client(async path=>{calls.push(path);return json({services:[]});}).list(),failure('unavailable'));
  assert.deepEqual(calls,[descriptorPath]);
  assert.equal(client(async ()=>assert.fail('restricted client made a request'),{principal:'learner'}),null);
});

test('GET-only regional pagination and detail project zero sensitive or routable provider fields', async () => {
  const opaque='A+/= opaque', requests=[];
  const c=client(async (path,opts)=>{
    requests.push(path);
    assert.equal(opts.method,'GET');assert.equal(opts.redirect,'error');assert.equal(opts.credentials,'same-origin');
    assert.equal(opts.mode,'same-origin');assert.equal(opts.cache,'no-store');assert.ok(opts.signal);assert.equal(opts.body,undefined);
    if(path===descriptorPath){assert.equal(opts.headers,undefined);return json(descriptor());}
    assert.deepEqual(opts.headers,{'X-Simulator-Service':'amplify','X-Simulator-Region':west});
    if(path==='/apps?maxResults=10')return json({apps:[raw('d111')],nextToken:opaque});
    if(path==='/apps?'+new URLSearchParams({maxResults:'10',nextToken:opaque}))return json({apps:[raw('d222')]});
    assert.equal(path,'/apps/d222');
    return json({app:raw('d222',{enableBranchAutoBuild:true,repository:'https://not-opened.invalid',defaultDomain:'not-linked.invalid'})});
  });
  const rows=await c.list();
  assert.deepEqual(rows.map(r=>r.id),['d111','d222']);
  const resolved=await c.detail(rows[1]);
  assert.deepEqual(Object.keys(resolved),['id','arn','name','platform','createdAt','updatedAt','branchAutoBuild']);
  assert.equal(resolved.branchAutoBuild,true);
  assert.equal((await c.list())[1].id,'d222');
  await assert.rejects(c.detail(rows[1]),failure('stale'));
  await assert.rejects(c.detail({...rows[1]}),failure('stale'));
  assert.equal(requests.filter(path=>path.endsWith('/d222')).length,1);
});

test('foreign, duplicate and repeated pages fail closed, not a false empty list', async () => {
  for (const responses of [
    [{apps:[raw('d111',{appArn:`arn:aws:amplify:${east}:${account}:apps/d111`})]}],
    [{apps:[raw('d111',{appArn:`arn:aws:amplify:${west}:999999999999:apps/d111`})]}],
    [{apps:[raw('d111'),raw('d111')]}],
    [{apps:[raw('d111',{platform:'OTHER'})]}],
    [{apps:[raw('d111')],nextToken:'x'},{apps:[raw('d222')],nextToken:'x'}],
    [{apps:[raw('d111')],nextToken:'x'},{apps:[]}],
    [{apps:[],nextToken:'x'}],
  ]) {
    const c=client(async path=>path===descriptorPath?json(descriptor()):json(responses.shift()));
    await assert.rejects(c.list(),failure('malformed'));
  }
  await assert.rejects(client(async path=>path===descriptorPath?json(descriptor()):json({secret:'not shown'},403)).list(),failure('denied'));
  assert.deepEqual(await client(async path=>path===descriptorPath?json(descriptor()):json({apps:[]})).list(),[]);
});

test('retired list, stale detail and genuine missing app are distinguishable', async () => {
  let release, entered;
  const held=new Promise(done=>{release=done;}), firstSeen=new Promise(done=>{entered=done;});
  let heldOnce=false;
  const c=client(async path=>{
    if(path===descriptorPath)return json(descriptor());
    if(path.startsWith('/apps?'))return json({apps:[raw('d111'),raw('d222'),raw('d333'),raw('d444')]});
    if(path==='/apps/d111'&&!heldOnce){heldOnce=true;entered();await held;return json({app:raw('d111')});}
    if(path==='/apps/d222')return json({app:raw('d222')});
    if(path==='/apps/d444')return json({app:raw('d444',{createTime:1720000009})});
    return json({},404);
  });
  const rows=await c.list();
  const old=assert.rejects(c.detail(rows[0]),failure('stale'));
  await firstSeen;
  assert.equal((await c.detail(rows[1])).id,'d222');
  release();
  await old;
  await assert.rejects(c.detail(rows[2]),failure('missing'));
  await assert.rejects(c.detail(rows[3]),failure('stale'));

  const abort=new AbortController();
  let operated=false;
  const retired=client(async (path)=>{
    if(path!==descriptorPath){operated=true;assert.fail('retired capability response made a native request');}
    return new Response(new ReadableStream({pull(controller) {
      controller.enqueue(new TextEncoder().encode(JSON.stringify(descriptor())));
      controller.close(); abort.abort();
    }}),{headers:{'content-type':'application/json'}});
  });
  await assert.rejects(retired.list(abort.signal),{name:'AbortError'});
  assert(!operated);
});

test('streamed local bodies are checked before exposing any configuration', async () => {
  for (const bytes of [new Uint8Array([0xff,0xff]),new Uint8Array(2*1024*1024+1)]) {
    const c=client(async path=>path===descriptorPath?json(descriptor()):
      new Response(new ReadableStream({start(ctl){ctl.enqueue(bytes);ctl.close();}}),{headers:{'content-type':'application/json'}}));
    await assert.rejects(c.list(),failure('malformed'));
  }
});
