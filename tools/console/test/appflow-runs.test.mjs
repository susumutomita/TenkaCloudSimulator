import test from 'node:test';
import assert from 'node:assert/strict';
import {appFlowStarted,appFlowError,appFlowRunnable,appFlowRuns,appFlowStart} from '../src/appflow-runs.mjs';

const reply=(status,body)=>({ok:status>=200&&status<300,status,text:async()=>body===undefined?'':typeof body==='string'?body:JSON.stringify(body)});
const run=n=>({executionId:'id-'+n,executionStatus:'Successful',startedAt:1796903017.444,executionResult:{bytesWritten:n}});

test('runs follow every nextToken once and keep the API order', async () => {
  const sent=[];
  const request=async(path,options)=>{
    const input=JSON.parse(options.body);sent.push({path,input,headers:options.headers});
    return input.nextToken?reply(200,{flowExecutions:[run(2)]}):reply(200,{flowExecutions:[run(1)],nextToken:'t1'});
  };
  const rows=await appFlowRuns(request,'ap-northeast-1','copy');
  assert.deepEqual(rows.map(r=>[r.id,r.bytes]),[['id-1',1],['id-2',2]]);
  assert.equal(sent.length,2);
  assert.equal(sent[0].path,'/describe-flow-execution-records');
  assert.deepEqual(sent[0].headers,{'Content-Type':'application/json','X-Simulator-Service':'appflow','X-Simulator-Region':'ap-northeast-1'});
  assert.equal(sent[1].input.nextToken,'t1');
});

test('an empty body is a page without runs', async () => {
  assert.deepEqual(await appFlowRuns(async()=>reply(200),'us-east-1','copy'),[]);
  assert.deepEqual(await appFlowRuns(async()=>reply(200,{}),'us-east-1','copy'),[]);
});

test('a repeated token, an endless list and bad bodies are refused', async () => {
  await assert.rejects(appFlowRuns(async()=>reply(200,{flowExecutions:[],nextToken:'same'}),'us-east-1','copy'),/too many pages/);
  let n=0;
  await assert.rejects(appFlowRuns(async()=>reply(200,{flowExecutions:[],nextToken:'t'+n++}),'us-east-1','copy'),/too many pages/);
  await assert.rejects(appFlowRuns(async()=>reply(200,'not json'),'us-east-1','copy'),/unreadable/);
  await assert.rejects(appFlowRuns(async()=>reply(200,{flowExecutions:'x'}),'us-east-1','copy'),/unreadable/);
});

test('start returns the execution id and shows the service message for every refusal', async () => {
  assert.equal(await appFlowStart(async(path,o)=>{assert.equal(path,'/start-flow');assert.deepEqual(JSON.parse(o.body),{flowName:'copy'});return reply(200,{executionId:'e1'})},'us-east-1','copy'),'e1');
  for(const [status,label] of [[409,'Conflict'],[402,'Quota exceeded'],[403,'Access denied'],[404,'Not found']]) {
    await assert.rejects(appFlowStart(async()=>reply(status,{message:'refused here'}),'us-east-1','copy'),new RegExp(label+' \\(HTTP '+status+'\\): refused here'));
  }
  await assert.rejects(appFlowStart(async()=>reply(500),'us-east-1','copy'),/AppFlow error \(HTTP 500\)\./);
  await assert.rejects(appFlowStart(async()=>reply(200),'us-east-1','copy'),/no execution id/);
  assert.equal(appFlowError(400,null),'Invalid request (HTTP 400).');
});

test('only OnDemand flows with a usable name can be started', () => {
  assert.deepEqual(appFlowRunnable({flowName:'copy',triggerConfig:{triggerType:'OnDemand'}}),{ok:true,reason:''});
  assert.equal(appFlowRunnable({flowName:'copy',triggerConfig:{triggerType:'Scheduled'}}).reason,'trigger');
  assert.equal(appFlowRunnable({flowName:'bad name'}).reason,'unknown');
  assert.equal(appFlowRunnable(null).reason,'unknown');
});

test('the start time renders epoch seconds with a fraction and never throws', () => {
  assert.equal(appFlowStarted(1796903017.444),'2026-12-10T11:43:37.444Z');
  assert.equal(appFlowStarted('1796903017.444'),'2026-12-10T11:43:37.444Z');
  for (const bad of [undefined,null,'','2026-12-10T11:43:37.444Z',NaN,Infinity,1e300]) assert.equal(appFlowStarted(bad),'-');
});
