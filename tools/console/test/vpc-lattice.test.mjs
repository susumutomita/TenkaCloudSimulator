import assert from 'node:assert/strict';
import {test} from 'node:test';
import {associationRow,latticeOperations,latticeTarget,latticeView,listAssociations,readPolicy} from '../src/vpc-lattice.mjs';

const region='us-east-1';
const sn='sn-0123456789abcdefg', svc='svc-0123456789abcdefg', other='svc-abcdefg0123456789';
const network={kind:'serviceNetwork',id:sn,arn:`arn:aws:vpc-lattice:us-east-1:000000000000:servicenetwork/${sn}`};
const service={kind:'service',id:svc,arn:`arn:aws:vpc-lattice:us-east-1:000000000000:service/${svc}`};
const descriptor={model:'vpc-lattice',operations:['GetService',...latticeOperations]};
const sa=(n,serviceId=svc)=>({id:'snsa-'+String(n).padStart(17,'0'),status:'ACTIVE',serviceId,serviceName:'shop',serviceNetworkId:sn,serviceNetworkName:'net',
  createdAt:'2026-11-06T12:00:00.000Z',dnsEntry:{domainName:'shop.invalid'}});
const va=n=>({id:'snva-'+String(n).padStart(17,'0'),status:'ACTIVE',vpcId:'vpc-0123456789abcdef0',serviceNetworkId:sn,serviceNetworkName:'net',createdAt:'2026-11-06T12:00:00.000Z'});
const policy='{"Statement":[{"Effect":"Allow","Principal":"*","Action":"*","Resource":"*"}]}';
const missing={status:404,code:'ResourceNotFoundException',body:{message:'no policy',resourceId:sn,resourceType:'authpolicy'}};

const reply=answer=>{
  if(typeof answer.status==='number'&&answer.status!==204)return {ok:false,status:answer.status,headers:{get:name=>name==='X-Amzn-ErrorType'?answer.code??'':null},
    text:async()=>answer.raw??JSON.stringify(answer.body??{})};
  if(answer.status===204)return {ok:true,status:204,headers:{get:()=>null},text:async()=>{throw Error('a 204 has no body to read')}};
  return {ok:true,status:200,headers:{get:()=>null},text:async()=>answer.raw??JSON.stringify(answer)};
};
// Answers by method and path; a function answer may wait before it answers.
function server(routes){
  const calls=[];
  const request=async(path,options)=>{
    calls.push({path,method:options.method,body:options.body,headers:options.headers,signal:options.signal});
    const key=options.method+' '+path;
    const answer=routes[key];
    if(answer===undefined)throw Error('unexpected request '+key);
    const value=typeof answer==='function'?await answer(options):Array.isArray(answer)?answer.shift():answer;
    if(options.signal?.aborted){const error=Error('aborted');error.name='AbortError';throw error}
    return reply(value);
  };
  return {request,calls};
}
const listPath=(kind,filter,id,token)=>`/servicenetwork${kind}associations?${filter}=${id}`+(token?'&nextToken='+token:'');
function open(routes,target=network){
  const seen=[];
  const {request,calls}=server(routes);
  const view=latticeView({request,region,target,notify:state=>seen.push(state)});
  return {view,calls,seen,last:()=>seen.at(-1)};
}
const networkRoutes=extra=>({[`GET ${listPath('service','serviceNetworkIdentifier',sn)}`]:{items:[sa(1)]},[`GET ${listPath('vpc','serviceNetworkIdentifier',sn)}`]:{items:[va(1)]},
  [`GET /authpolicy/${sn}`]:{policy,state:'Inactive',lastUpdatedAt:'2026-11-06T12:00:00.000Z'},...extra});

test('only a service network or service of the selected Region with the native operations bound gets the panel',()=>{
  assert.deepEqual(latticeTarget(descriptor,{kind:'serviceNetwork'},{id:sn,arn:network.arn},region),network);
  assert.deepEqual(latticeTarget(descriptor,{kind:'service'},{id:svc,arn:service.arn},region),service);
  assert.equal(latticeTarget(descriptor,{kind:'listener'},{id:sn,arn:network.arn},region),null);
  assert.equal(latticeTarget(descriptor,{kind:'targetGroup'},{id:'tg-0123456789abcdefg',arn:'arn:aws:vpc-lattice:us-east-1:000000000000:targetgroup/tg-0123456789abcdefg'},region),null);
  assert.equal(latticeTarget({...descriptor,model:'elbv2'},{kind:'service'},{id:svc,arn:service.arn},region),null);
  assert.equal(latticeTarget(descriptor,{kind:'service'},{id:svc,arn:service.arn},'ap-northeast-1'),null);
  assert.equal(latticeTarget(descriptor,{kind:'service'},{id:svc,arn:network.arn},region),null);
  assert.equal(latticeTarget(descriptor,{kind:'service'},{id:sn,arn:service.arn},region),null);
  assert.equal(latticeTarget(descriptor,{kind:'service'},{id:svc},region),null);
  assert.equal(latticeTarget(descriptor,{kind:'service'},null,region),null);
  assert.equal(latticeTarget(descriptor,{kind:'serviceNetwork'},{id:sn,arn:network.arn.replace(':vpc-lattice:',':ec2:')},region),null);
  for(const operation of latticeOperations)
    assert.equal(latticeTarget({model:'vpc-lattice',operations:latticeOperations.filter(o=>o!==operation)},{kind:'service'},{id:svc,arn:service.arn},region),null);
});

test('association rows keep only members of the resource they were listed for',()=>{
  assert.deepEqual(associationRow('service',sa(1),network),{id:sa(1).id,status:'ACTIVE',network:sn,networkName:'net',created:'2026-11-06T12:00:00.000Z',other:svc,name:'shop',domain:'shop.invalid'});
  assert.deepEqual(associationRow('vpc',va(1),network),{id:va(1).id,status:'ACTIVE',network:sn,networkName:'net',created:'2026-11-06T12:00:00.000Z',other:'vpc-0123456789abcdef0',name:''});
  assert.equal(associationRow('service',sa(1),service).other,svc);
  for(const [kind,item,target] of [['service',{...sa(1),id:'snva-00000000000000001'},network],['service',{...sa(1),status:1},network],['service',{...sa(1),serviceNetworkId:'sn-other000000000000'},network],
    ['service',sa(1,other),service],['vpc',{...va(1),vpcId:undefined},network],['vpc',sa(1),network],['service',null,network],['service',{...sa(1),serviceId:undefined},network]])
    assert.throws(()=>associationRow(kind,item,target),/Invalid VPC Lattice association/);
});

test('every page of a list is read with its token, the first page without one',async()=>{
  const {request,calls}=server({[`GET ${listPath('service','serviceNetworkIdentifier',sn)}`]:{items:[sa(1)],nextToken:'t1'},
    [`GET ${listPath('service','serviceNetworkIdentifier',sn,'t1')}`]:{items:[sa(2,other)],nextToken:'t2'},
    [`GET ${listPath('service','serviceNetworkIdentifier',sn,'t2')}`]:{items:[sa(3,other)],nextToken:null}});
  const rows=await listAssociations(request,region,'service',network);
  assert.deepEqual(rows.map(r=>r.id),[sa(1).id,sa(2).id,sa(3).id]);
  assert.deepEqual(calls.map(c=>c.path),[listPath('service','serviceNetworkIdentifier',sn),listPath('service','serviceNetworkIdentifier',sn,'t1'),listPath('service','serviceNetworkIdentifier',sn,'t2')]);
  assert.deepEqual(calls[0].headers,{'X-Simulator-Service':'vpc-lattice','X-Simulator-Region':region});
  // A service lists by its own identifier.
  const byService=server({[`GET ${listPath('service','serviceIdentifier',svc)}`]:{items:[sa(1)]}});
  assert.equal((await listAssociations(byService.request,region,'service',service)).length,1);
});

test('a repeated, empty-page or malformed token and a malformed list are errors, not an endless or silent list',async()=>{
  const first=`GET ${listPath('vpc','serviceNetworkIdentifier',sn)}`;
  for(const routes of [{[first]:{items:[va(1)],nextToken:'t1'},[`GET ${listPath('vpc','serviceNetworkIdentifier',sn,'t1')}`]:{items:[va(2)],nextToken:'t1'}},
    {[first]:{items:[],nextToken:'t1'}},{[first]:{items:[va(1)],nextToken:7}},{[first]:{items:[va(1)],nextToken:''}}])
    await assert.rejects(listAssociations(server(routes).request,region,'vpc',network),/Invalid VPC Lattice page token/);
  await assert.rejects(listAssociations(server({[first]:{}}).request,region,'vpc',network),/Invalid VPC Lattice association list/);
  await assert.rejects(listAssociations(server({[first]:{raw:'<html>'}}).request,region,'vpc',network),/not JSON/);
  await assert.rejects(listAssociations(server({[first]:{status:403,body:{message:'IAM evaluation: explicit-deny'}}}).request,region,'vpc',network),/explicit-deny/);
  await assert.rejects(listAssociations(server({[first]:{status:500,raw:'oops'}}).request,region,'vpc',network),/HTTP 500/);
  const endless={};
  for(let i=0;i<25;i++)endless[`GET ${listPath('vpc','serviceNetworkIdentifier',sn,i?'t'+i:'')}`]={items:[va(i)],nextToken:'t'+(i+1)};
  await assert.rejects(listAssociations(server(endless).request,region,'vpc',network),/more pages/);
});

test('a resource without an auth policy reads as none, and any other failure stays a failure',async()=>{
  assert.equal(await readPolicy(server({[`GET /authpolicy/${sn}`]:missing}).request,region,network),null);
  assert.deepEqual(await readPolicy(server({[`GET /authpolicy/${sn}`]:{policy,state:'Active'}}).request,region,network),{policy,state:'Active',updated:''});
  // The service network itself is missing: not "no policy".
  await assert.rejects(readPolicy(server({[`GET /authpolicy/${sn}`]:{...missing,body:{message:'gone',resourceType:'servicenetwork'}}}).request,region,network),/gone/);
  await assert.rejects(readPolicy(server({[`GET /authpolicy/${sn}`]:{status:403,code:'AccessDeniedException',body:{message:'denied'}}}).request,region,network),/denied/);
  await assert.rejects(readPolicy(server({[`GET /authpolicy/${sn}`]:{policy,state:'Broken'}}).request,region,network),/Invalid VPC Lattice auth policy/);
  await assert.rejects(readPolicy(server({[`GET /authpolicy/${sn}`]:{state:'Active'}}).request,region,network),/Invalid VPC Lattice auth policy/);
});

test('a service network loads both lists and its policy; a service loads its associations and policy only',async()=>{
  const ui=open(networkRoutes());
  await ui.view.load();
  const state=ui.last();
  assert.deepEqual([state.service.rows.length,state.vpc.rows.length,state.policy.value.state],[1,1,'Inactive']);
  assert.deepEqual([state.service.loading,state.vpc.loading,state.policy.loading,state.write.busy],[false,false,false,false]);
  const own=open({[`GET ${listPath('service','serviceIdentifier',svc)}`]:{items:[sa(1)]},[`GET /authpolicy/${svc}`]:missing},service);
  await own.view.load();
  assert.deepEqual(own.calls.map(c=>c.path).sort(),[`/authpolicy/${svc}`,listPath('service','serviceIdentifier',svc)].sort());
  assert.equal(own.last().policy.value,null);
  assert.equal(own.last().policy.error,'');
});

test('each section keeps its own failure, and a later success elsewhere does not hide it',async()=>{
  const ui=open(networkRoutes({[`GET ${listPath('vpc','serviceNetworkIdentifier',sn)}`]:{status:403,body:{message:'VPC list denied'}},
    [`GET /authpolicy/${sn}`]:{status:500,body:{message:'policy unreadable'}},
    'POST /servicenetworkserviceassociations':{id:sa(2).id,status:'ACTIVE'}}));
  await ui.view.load();
  assert.deepEqual([ui.last().service.error,ui.last().vpc.error,ui.last().policy.error],['','VPC list denied','policy unreadable']);
  assert.equal(await ui.view.associate('service',other),true);
  const state=ui.last();
  assert.deepEqual([state.write.done,state.write.error,state.vpc.error,state.policy.error],['associated','','VPC list denied','policy unreadable']);
  assert.deepEqual(state.vpc.rows,[]);
  // The write reloaded only the list it changed.
  assert.deepEqual(ui.calls.slice(3).map(c=>c.method+' '+c.path),['POST /servicenetworkserviceassociations','GET '+listPath('service','serviceNetworkIdentifier',sn)]);
});

test('writes send the identifiers of the resource the view was opened for and handle a 204 without a body',async()=>{
  const ui=open(networkRoutes({'POST /servicenetworkserviceassociations':{id:sa(2).id},'POST /servicenetworkvpcassociations':{id:va(2).id},
    [`DELETE /servicenetworkvpcassociations/${va(1).id}`]:{id:va(1).id,status:'DELETE_IN_PROGRESS'},[`PUT /authpolicy/${sn}`]:{policy,state:'Inactive'},[`DELETE /authpolicy/${sn}`]:{status:204}}));
  await ui.view.load();
  await ui.view.associate('service',other);
  await ui.view.associate('vpc','vpc-0fedcba9876543210');
  await ui.view.disassociate('vpc',va(1).id);
  await ui.view.savePolicy(policy);
  assert.equal(ui.last().write.done,'saved');
  assert.equal(await ui.view.deletePolicy(),true);
  assert.deepEqual([ui.last().write.done,ui.last().write.error],['deleted','']);
  const writes=ui.calls.filter(c=>c.method!=='GET');
  assert.deepEqual(writes.map(c=>[c.method,c.path,c.body]),[
    ['POST','/servicenetworkserviceassociations',JSON.stringify({serviceNetworkIdentifier:sn,serviceIdentifier:other})],
    ['POST','/servicenetworkvpcassociations',JSON.stringify({serviceNetworkIdentifier:sn,vpcIdentifier:'vpc-0fedcba9876543210'})],
    ['DELETE',`/servicenetworkvpcassociations/${va(1).id}`,undefined],
    ['PUT',`/authpolicy/${sn}`,JSON.stringify({policy})],
    ['DELETE',`/authpolicy/${sn}`,undefined]]);
  assert.equal(writes[0].headers['Content-Type'],'application/json');
  assert.equal(writes[2].headers['Content-Type'],undefined);
});

test('a refused write reports in its own slot, reloads nothing and leaves the lists as they were',async()=>{
  const ui=open(networkRoutes({[`PUT /authpolicy/${sn}`]:{status:400,code:'ValidationException',body:{message:'The auth policy is not valid: Condition'}}}));
  await ui.view.load();
  const before=ui.calls.length;
  assert.equal(await ui.view.savePolicy('{"Statement":[]}'),false);
  const state=ui.last();
  assert.deepEqual([state.write.error,state.write.done,state.write.busy],['The auth policy is not valid: Condition','',false]);
  assert.equal(ui.calls.length,before+1);
  assert.equal(state.policy.value.policy,policy);
  assert.equal(state.service.rows.length,1);
});

test('a second write while one is in flight is not sent',async()=>{
  let release;
  const held=new Promise(resolve=>{release=resolve});
  const ui=open(networkRoutes({[`PUT /authpolicy/${sn}`]:async()=>{await held;return {policy,state:'Inactive'}}}));
  await ui.view.load();
  const first=ui.view.savePolicy(policy);
  assert.equal(ui.last().write.busy,true);
  assert.equal(await ui.view.deletePolicy(),false);
  assert.equal(await ui.view.associate('service',other),false);
  release();
  assert.equal(await first,true);
  assert.deepEqual(ui.calls.filter(c=>c.method!=='GET').map(c=>c.method),['PUT']);
});

test('answers that arrive after the view was closed change nothing, for loads and for writes',async()=>{
  let releaseList,releaseWrite;
  const heldList=new Promise(resolve=>{releaseList=resolve}),heldWrite=new Promise(resolve=>{releaseWrite=resolve});
  // The earlier resource: its service list and its policy write answer only when released.
  const old=open(networkRoutes({[`GET ${listPath('service','serviceNetworkIdentifier',sn)}`]:async()=>{await heldList;return {items:[sa(1)]}},
    [`PUT /authpolicy/${sn}`]:async()=>{await heldWrite;return {policy,state:'Inactive'}}}));
  const loading=old.view.load();
  await new Promise(resolve=>setImmediate(resolve));
  const writing=old.view.savePolicy(policy);
  const shown=old.seen.length;
  // The user selects another resource: the panel closes the old view and opens a new one.
  old.view.close();
  const next=open({[`GET ${listPath('service','serviceIdentifier',svc)}`]:{items:[]},[`GET /authpolicy/${svc}`]:missing},service);
  await next.view.load();
  releaseList();releaseWrite();
  await loading;
  assert.equal(await writing,false);
  assert.equal(old.seen.length,shown,'the closed view notified after it was closed');
  assert.equal(old.calls.every(c=>c.signal.aborted),true);
  // No reload followed the write of the closed view.
  assert.equal(old.calls.filter(c=>c.path===`/authpolicy/${sn}`&&c.method==='GET').length,1);
  assert.deepEqual([next.last().target.id,next.last().service.rows.length,next.last().policy.value],[svc,0,null]);
  assert.equal(await old.view.deletePolicy(),false);
  assert.equal(old.calls.some(c=>c.method==='DELETE'),false);
});

test('a write during the first load shows the list and policy the write reloaded, whatever answers last',async()=>{
  let releaseList,releasePolicy;
  const heldList=new Promise(resolve=>{releaseList=resolve}),heldPolicy=new Promise(resolve=>{releasePolicy=resolve});
  const services=`GET ${listPath('service','serviceNetworkIdentifier',sn)}`,policyPath=`GET /authpolicy/${sn}`;
  // The first reads answer with the state before the writes, and only when released.
  const lists=[async()=>{await heldList;return {items:[sa(1)]}},async()=>({items:[sa(1),sa(2,other)]})];
  const policies=[async()=>{await heldPolicy;return missing},async()=>({policy,state:'Inactive'})];
  const ui=open(networkRoutes({[services]:()=>lists.shift()(),[policyPath]:()=>policies.shift()(),
    'POST /servicenetworkserviceassociations':{id:sa(2).id,status:'ACTIVE'},[`PUT /authpolicy/${sn}`]:{policy,state:'Inactive'}}));
  const loading=ui.view.load();
  await new Promise(resolve=>setImmediate(resolve));
  // Associate and Save are enabled while the first reads are on their way.
  assert.equal(await ui.view.associate('service',other),true);
  assert.equal(await ui.view.savePolicy(policy),true);
  assert.deepEqual([ui.last().service.rows.map(r=>r.id),ui.last().policy.value?.policy],[[sa(1).id,sa(2).id],policy]);
  releaseList();releasePolicy();
  await loading;
  const state=ui.last();
  assert.deepEqual([state.service.rows.map(r=>r.id),state.service.loading,state.policy.value?.policy,state.policy.loading],[[sa(1).id,sa(2).id],false,policy,false]);
  assert.equal(ui.calls.filter(c=>c.path===listPath('service','serviceNetworkIdentifier',sn)).length,2);
});
