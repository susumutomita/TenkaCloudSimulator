import assert from 'node:assert/strict';
import test from 'node:test';
import {eligibleSplitVersions, readServiceSplit, splitDraft, splitMatches, splitPlan, trafficSplitScope, writeServiceSplit} from '../src/gcp-appengine-traffic-split.mjs';

const project = 'test-project', name = 'apps/test-project/services/default';
const endpoint = '/_simulator/providers/gcp/appengine/';
const capability = {project, endpoint, methods: ['apps.services.get', 'apps.services.patch', 'apps.services.versions.list']};
const ref = {id:'default', name};
const version = (id, servingStatus = 'SERVING') => ({id,name:name+'/versions/'+id,runtime:'python312',env:'standard',servingStatus});
const versions = [version('v2'), version('v1'), version('old','STOPPED')];
const scope = trafficSplitScope(capability, ref, versions);
const saved = (split, resource = ref) => ({...resource, split});
const current = {allocations:{v1:1}};
const desired = {shardBy:'COOKIE', allocations:{v1:0.875, v2:0.125}};
const response = (split, meta = {}) => ({name:'apps/test-project/operations/11112222-aaaa-bbbb-cccc-123456789abc',
  done:true,metadata:{method:'google.appengine.v1.Services.UpdateService',target:name,...meta},
  response:{...saved(split),'@type':'type.googleapis.com/google.appengine.v1.Service'}});
const json = data => Response.json(data);

test('App Engine split is available only for one advertised local version set', () => {
  assert.equal(scope.path, endpoint+'v1/'+name);
  assert.deepEqual(scope.versions,[['old',false],['v1',true],['v2',true]]);
  for (const cap of [null, {...capability,methods:['apps.services.get']},
    {...capability,endpoint:'https://appengine.googleapis.com/'}, {...capability,project:'other-project'},
    {...capability,project:'test-project\n'}]) assert.equal(trafficSplitScope(cap,ref,versions),null);
  for (const list of [[version('v1')], [version('v1'), version('v1')], [version('v1'), version('v2','STOPPED')],
    [version('v1'), {...version('v2'),name:'apps/test-project/services/peer/versions/v2'}],
    [version('v1'), version('a-dot-b')], [version('v1'), version('latest')]]) {
    assert.equal(trafficSplitScope(capability,ref,list),null);
  }
});

test('percent parsing is exact and never routes new allocations to a stopped version', async () => {
  const existing=await readServiceSplit(async () => json(saved(current)),scope);
  assert.deepEqual(splitDraft(existing,scope),{shardBy:'IP',percents:{old:'0',v1:'100',v2:'0'}});
  const make=(shardBy,v1,v2,old='0')=>splitPlan({shardBy,percents:{old,v1,v2}},scope);
  assert.ok(splitMatches(make('IP','100.0','0'),existing));
  assert.deepEqual([...make('RANDOM','87.5','12.5').shares],[['v1',875],['v2',125]]);
  for (const plan of [make('IP','87.5','12.5'),make('COOKIE','87.55','12.45'),
    make('COOKIE','0','90','10'),make('IP','80','10'),make('IP','90','20'),
    make('IP','1e2','0'),make('IP','100\n','0'),make('HTTP','100','0')]) assert.equal(plan,null);
  const named=trafficSplitScope(capability,ref,[version('constructor'),version('v2')]);
  assert.equal(splitPlan({shardBy:'IP',percents:{v2:'100'}},named),null);
});

test('same-origin service Get, PATCH split only, and exact matching scoped receipts', async () => {
  const calls=[], {signal}=new AbortController();
  const plan=splitPlan({shardBy:'COOKIE',percents:{old:'0',v1:'87.5',v2:'12.5'}},scope);
  const request=async (path,options)=>{calls.push([path,options]);return json(options.method==='PATCH'?response(desired):saved(desired));};
  await writeServiceSplit(request,scope,plan,signal);
  assert.ok(splitMatches(await readServiceSplit(request,scope,signal),plan));
  assert.deepEqual(calls.map(([path,{method,cache,credentials,redirect}])=>[path,method,cache,credentials,redirect]),
    [[scope.path+'?updateMask=split','PATCH','no-store','same-origin','error'],
      [scope.path,'GET','no-store','same-origin','error']]);
  assert.deepEqual(JSON.parse(calls[0][1].body),{split:desired});
  assert.ok(calls.every(([, options])=>options.signal===signal));
  for (const data of [
    saved(desired,{id:'default',name:'apps/peer/services/default'}),
    saved({shardBy:'COOKIE',allocations:{v1:0.5,peer:0.5}}),
    saved({shardBy:'IP',allocations:{v1:0.875,v2:0.125}}),
    saved({shardBy:'RANDOM',allocations:{v1:0.875,v2:0.120}}),
  ]) await assert.rejects(readServiceSplit(async()=>json(data),scope),/Invalid local App Engine/);
  for (const data of [response(desired,{target:'apps/test-project/services/peer'}),response(current),
    {...response(desired),done:false},{...response(desired),error:{code:7}}]) {
    await assert.rejects(writeServiceSplit(async()=>json(data),scope,plan),/Invalid local App Engine/);
  }
  const aborted=AbortSignal.abort();
  await assert.rejects(readServiceSplit(async()=>assert.fail('already retired'),scope,aborted),{name:'AbortError'});
});

test('fresh BASIC version inventory cannot authorize a stopped, missing or cross-service version', async () => {
  const plan=splitPlan({shardBy:'COOKIE',percents:{old:'0',v1:'87.5',v2:'12.5'}},scope);
  const lookup=page=>eligibleSplitVersions(async(path,opts)=>{
    assert.equal(path,scope.path+'/versions?pageSize=100'); assert.equal(opts.method,'GET'); return json(page);
  },scope,plan);
  assert.equal(await lookup({versions}),true);
  assert.equal(await lookup({versions:[version('v1'),version('v2','STOPPED')]}),false);
  assert.equal(await lookup({versions:[version('v1')]}),false);
  await assert.rejects(lookup({versions,nextPageToken:'partial'}),/Invalid local App Engine/);
  await assert.rejects(lookup({versions:[...versions,{...version('alt'),name:'apps/test-project/services/other/versions/alt'}]}),/Invalid local App Engine/);
});
