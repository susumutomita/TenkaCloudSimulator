import assert from 'node:assert/strict';
import test from 'node:test';
import {computeGlobalOperations,hasComputeGlobalOperations} from '../src/gcp-compute-operations.mjs';

const project='local-fixture', version='v1', endpoint='/_simulator/providers/gcp/compute/compute/v1/';
const descriptor={name:'compute',version,endpoint,methods:['globalOperations.list','globalOperations.get']};
const ownerScope='projects/'+project+'/global/';
const collection=endpoint+ownerScope+'operations', stored='https://www.googleapis.com/compute/v1/'+ownerScope;
const name='operation-1796120632094-70e108d12ff7fa0d', another='operation-1796120632095-80e108d12ff7fa0d';
const insertTime='2026-12-01T10:23:52.094123456Z';
const raw={kind:'compute#operation', name,id:'8167142140043547843',operationType:'insert',status:'DONE',
  targetLink:stored+'networks/local-fixture',targetId:'6983851988532258236',selfLink:stored+'operations/'+name,insertTime,endTime:insertTime};
const list=items=>({kind:'compute#operationList',items});
const signal=()=>new AbortController().signal;
const absent=()=>assert.fail('unexpected request or body parse');

test('needs the selected project and both native Compute Engine v1 Global methods',()=>{
  assert.ok(hasComputeGlobalOperations(project,descriptor));
  for(const [p,d] of [
    [null,descriptor],['ABC',descriptor],['wrong/project',descriptor],
    [project,{...descriptor,endpoint:'/different/'}],[project,{...descriptor,name:'alloydb'}],
    [project,{...descriptor,version:'v2'}],[project,{...descriptor,methods:['globalOperations.list']}],
  ]){
    assert.equal(hasComputeGlobalOperations(p,d),false);
    assert.throws(()=>computeGlobalOperations(absent,p,d),/not available/);
  }
});

test('pages and details are GETs in one project and Global scope; IDs are exact strings',async()=>{
  const marker='opaque +/%=cursor', read=signal(), calls=[];
  const api=computeGlobalOperations(async(path,options)=>{
    calls.push([path,options]);
    return Response.json(path.endsWith('/'+name)?raw:{...list([raw]),...(calls.length===1?{nextPageToken:marker}:{})});
  },project,descriptor);
  assert.equal((await api.list('',read)).nextPageToken,marker);
  const second=await api.list(marker,read);
  assert.equal(second.nextPageToken,'');
  assert.equal(second.items[0].target,'networks/local-fixture');
  const detail=await api.get(name,read);
  const options={method:'GET',signal:read,cache:'no-store',credentials:'same-origin',redirect:'error'};
  assert.deepEqual(calls,[[collection+'?maxResults=20',options],
    [collection+'?'+new URLSearchParams({maxResults:'20',pageToken:marker}),options],
    [collection+'/'+name,options]]);
  assert.deepEqual(detail,{name,id:raw.id,operationType:'insert',status:'DONE',target:'networks/local-fixture',
    targetLink:raw.targetLink,targetId:raw.targetId,insertTime,startTime:undefined,endTime:insertTime});
  const empty=await computeGlobalOperations(async()=>Response.json(list([])),project,descriptor).list('',signal());
  assert.deepEqual(empty,{items:[],nextPageToken:''});
});

test('rejects empty or malformed records, foreign zones/projects, duplicate rows and repeated cursors',async()=>{
  for(const wrong of [
    null,{...raw,name:'not-an-operation'}, {...raw,id:Number(raw.id)}, {...raw,insertTime:'yesterday'},
    {...raw,selfLink:raw.selfLink.replace(project,'different-fixture')},
    {...raw,region:'us-central1'}, {...raw,zone:'us-central1-a'},
    {...raw,targetLink:raw.targetLink.replace(project,'different-fixture')},
    {...raw,targetLink:raw.targetLink.replace('/global/','/zones/us-central1-a/')},
  ]){
    const api=computeGlobalOperations(async()=>Response.json(list([wrong])),project,descriptor);
    await assert.rejects(api.list('',signal()),/Invalid saved Global operation/);
  }
  const api=computeGlobalOperations(async()=>Response.json(list([raw,raw])),project,descriptor);
  await assert.rejects(api.list('',signal()),/Repeated operation/);
  const stale=computeGlobalOperations(async()=>Response.json({...list([raw]),nextPageToken:'same'}),project,descriptor);
  await assert.rejects(stale.list('same',signal()),/Invalid next/);
  const moved=computeGlobalOperations(async()=>Response.json({...raw,name:another,selfLink:stored+'operations/'+another}),project,descriptor);
  await assert.rejects(moved.get(name,signal()),/Unexpected saved Global operation/);
});

test('invalid selections never issue requests and denied or missing results never parse or fall back',async()=>{
  const no=computeGlobalOperations(absent,project,descriptor);
  await assert.rejects(no.get('unknown-name',signal()),/Invalid Global operation name/);
  await assert.rejects(no.list(null,signal()),/Invalid Global operations page token/);
  await assert.rejects(no.list('x'.repeat(2049),signal()),/Invalid Global operations page token/);
  for (const status of [401,403,404]) {
    const calls=[];
    const client=computeGlobalOperations(async path=>{calls.push(path);return {ok:false,status,json:absent};},project,descriptor);
    await assert.rejects(client.list('',signal()),/read failed/);
    await assert.rejects(client.get(name,signal()),/read failed/);
    assert.deepEqual(calls,[collection+'?maxResults=20',collection+'/'+name]);
  }
});

test('abort prevents request, parsing late headers and publishing late body',async()=>{
  const start=new AbortController();start.abort();
  await assert.rejects(computeGlobalOperations(absent,project,descriptor).list('',start.signal),{name:'AbortError'});
  const headers=new AbortController();
  const beforeBody=computeGlobalOperations(async()=>{
    headers.abort();return {ok:true,status:200,json:absent};
  },project,descriptor);
  await assert.rejects(beforeBody.get(name,headers.signal),{name:'AbortError'});
  const body=new AbortController();
  const afterBody=computeGlobalOperations(async()=>({ok:true,status:200,json:async()=>{
    body.abort();return list([raw]);
  }}),project,descriptor);
  await assert.rejects(afterBody.list('',body.signal),{name:'AbortError'});
});
