import assert from 'node:assert/strict';
import test from 'node:test';
import {activeDeploymentPath,readActiveDeployment} from '../src/apigateway-deployment.mjs';

const region='ap-northeast-1', apiId='abc123def0', deploymentId='123abc456d';
const stage={stageName:'prod_v1',deploymentId};
const selection={region,apiId,stage};
const path='/restapis/'+apiId+'/deployments/'+deploymentId;
const createdDate=1764673200.123;
const createdAt=new Date(Math.round(createdDate*1000)).toISOString();
const signal=()=>new AbortController().signal;
const ok=(value)=>Response.json(value,{status:200});
const absent=()=>assert.fail('no request should have been sent');

test('reads one exact native deployment in the selected Region and projects only its saved metadata', async ()=>{
  assert.equal(activeDeploymentPath(region,apiId,stage),path);
  const current=signal(), calls=[];
  const result=await readActiveDeployment(async (...args)=>{
    calls.push(args);
    return ok({id:deploymentId,createdDate,description:'Release\nnotes <current>'});
  },selection,current);
  assert.deepEqual(calls,[[path,{method:'GET',signal:current,cache:'no-store',credentials:'same-origin',redirect:'error',
    headers:{'X-Simulator-Service':'apigateway','X-Simulator-Region':region}}]]);
  assert.deepEqual(result,{description:'Release\nnotes <current>',createdAt});
  assert.deepEqual(await readActiveDeployment(async()=>ok({id:deploymentId,createdDate}),selection,signal()),{description:'',createdAt});
});

test('missing or invalid local identifiers never become request targets', async ()=>{
  for(const invalid of [
    {...selection,region:'unknown-region'},{...selection,apiId:'bad'},
    {...selection,stage:null},{...selection,stage:{...stage,stageName:''}},
    {...selection,stage:{...stage,deploymentId:undefined}},
    {...selection,stage:{...stage,deploymentId:'not-local'}},
    {...selection,stage:{...stage,stageName:'a'.repeat(129)}},
  ]) {
    assert.equal(activeDeploymentPath(invalid.region,invalid.apiId,invalid.stage),null);
    await assert.rejects(readActiveDeployment(absent,invalid,signal()),/Invalid active deployment selection/);
  }
});

test('denied and missing reads are not parsed and there is no alternative lookup', async ()=>{
  for (const status of [204,403,404]) {
    const calls=[];
    await assert.rejects(readActiveDeployment(async (target, options)=>{
      calls.push([target,options.method]);return {ok:status===204,status,json:absent};
    },selection,signal()),/read refused/);
    assert.deepEqual(calls,[[path,'GET']]);
  }
});

test('wrong deployment IDs, invalid timestamps and non-text descriptions are never rendered', async ()=>{
  const valid={id:deploymentId,createdDate};
  for (const invalid of [
    undefined,null,[],{...valid,id:'deadbeef00'}, {id:deploymentId},
    {...valid,createdDate:'2026-01-01T00:00:00Z'}, {...valid,createdDate:0},
    {...valid,createdDate:-1}, {...valid,createdDate:1e16}, {...valid,createdDate:null},
    {...valid,description:null},{...valid,description:{text:'non-text'}},
  ]) {
    await assert.rejects(readActiveDeployment(async()=>({ok:true,status:200,json:async()=>invalid}),selection,signal()),/Invalid/);
  }
  const invalidJSON=new Response('not JSON');await assert.rejects(readActiveDeployment(async()=>invalidJSON,selection,signal()),SyntaxError);
});

test('cancelled scope cannot start a read, parse late headers, or publish a late body', async ()=>{
  const before=new AbortController();before.abort();
  await assert.rejects(readActiveDeployment(absent,selection,before.signal),{name:'AbortError'});
  const headers=new AbortController();
  await assert.rejects(readActiveDeployment(async()=>{
    headers.abort();return {status:200,ok:true,json:absent};
  },selection,headers.signal),{name:'AbortError'});
  const body=new AbortController();
  await assert.rejects(readActiveDeployment(async()=>({status:200,ok:true,json:async()=>{
    body.abort();return {id:deploymentId,createdDate};
  }}),selection,body.signal),{name:'AbortError'});
});
