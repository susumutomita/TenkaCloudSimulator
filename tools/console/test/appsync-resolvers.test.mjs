import assert from 'node:assert/strict';
import {test} from 'node:test';
import {appSyncAPI,appSyncOperations,deleteResolver,listResolvers,readSchema,resolverRow,sequence,validTypeName} from '../src/appsync-resolvers.mjs';

const region='us-east-1';
const api={id:'geqk509jdqwkjjhgpe5lpkluuf',arn:'arn:aws:appsync:us-east-1:000000000000:apis/geqk509jdqwkjjhgpe5lpkluuf'};
const service={model:'appsync',operations:['GetGraphqlApi',...appSyncOperations]};
const resource={kind:'graphqlApi'};
const detail={apiId:api.id,arn:api.arn,name:'shop'};
const resolver=(field,extra={})=>({typeName:'Query',fieldName:field,dataSourceName:'none',kind:'UNIT',
  resolverArn:api.arn+'/types/Query/resolvers/'+field,requestMappingTemplate:'{}',responseMappingTemplate:'{}',...extra});

// A stand-in for the console request function: it records each call and
// answers from a list, like fetch after the console has checked the status.
function recorder(...answers){
  const calls=[];
  const request=async(path,options)=>{
    calls.push({path,...options});
    const answer=answers.shift();
    if(!answer)throw Error('unexpected request '+path);
    if(answer instanceof Error)throw answer;
    const body=typeof answer.body==='string'?answer.body:JSON.stringify(answer.body);
    return {status:answer.status??200,json:async()=>JSON.parse(body),text:async()=>body};
  };
  return {request,calls};
}
const failure=(code,message)=>Object.assign(Error(message),{code});

test('only a GraphQL API of the selected Region with every panel operation bound gets the panel',()=>{
  assert.deepEqual(appSyncAPI(service,resource,detail,region),api);
  for(const operation of appSyncOperations)
    assert.equal(appSyncAPI({...service,operations:service.operations.filter(name=>name!==operation)},resource,detail,region),null,operation);
  assert.equal(appSyncAPI({...service,model:'apigateway'},resource,detail,region),null);
  assert.equal(appSyncAPI(service,{kind:'api'},detail,region),null);
  assert.equal(appSyncAPI(service,resource,detail,'ap-northeast-1'),null);
  assert.equal(appSyncAPI(service,resource,null,region),null);
  for(const changed of [{apiId:'other'},{apiId:'GEQK509JDQWKJJHGPE5LPKLUUF'},{apiId:undefined},{arn:undefined},{arn:api.arn+'/x'},
    {arn:api.arn.replace('appsync','apigateway')},{arn:api.arn.replace('000000000000','12')},{arn:api.arn.replace(api.id,'a'.repeat(26))}])
    assert.equal(appSyncAPI(service,resource,{...detail,...changed},region),null,JSON.stringify(changed));
});

test('a type name follows the GraphQL name pattern',()=>{
  for(const name of ['Query','_a','A1_b'])assert.equal(validTypeName(name),true,name);
  for(const name of ['','1a','a b','a/b','a?b','é',undefined,7,'a'.repeat(65537)])assert.equal(validTypeName(name),false,String(name).slice(0,20));
});

test('the schema section reads the status and then the accepted definition',async()=>{
  const sdl='type Query { a: Int }';
  let r=recorder({body:{status:'SUCCESS',details:'The schema was stored with 1 types.'}},{body:sdl});
  assert.deepEqual(await readSchema(r.request,region,api),{status:'SUCCESS',details:'The schema was stored with 1 types.',definition:sdl});
  assert.deepEqual(r.calls.map(call=>[call.method,call.path]),[['GET','/v1/apis/'+api.id+'/schemacreation'],['GET','/v1/apis/'+api.id+'/schema?format=SDL']]);
  assert.deepEqual(r.calls[0].headers,{'X-Simulator-Service':'appsync','X-Simulator-Region':region});
  // Before the first attempt there is nothing to fetch.
  r=recorder({body:{status:'NOT_APPLICABLE'}});
  assert.deepEqual(await readSchema(r.request,region,api),{status:'NOT_APPLICABLE',details:'',definition:null});
  assert.equal(r.calls.length,1);
  // A failed attempt keeps the accepted definition; a failed first attempt has none.
  r=recorder({body:{status:'FAILED',details:'line 1'}},{body:sdl});
  assert.deepEqual(await readSchema(r.request,region,api),{status:'FAILED',details:'line 1',definition:sdl});
  r=recorder({body:{status:'FAILED',details:'line 1'}},failure('NotFoundException','404: The GraphQL API has no schema.'));
  assert.deepEqual(await readSchema(r.request,region,api),{status:'FAILED',details:'line 1',definition:null});
  // Any other failure is shown, including a missing definition after SUCCESS.
  r=recorder({body:{status:'FAILED',details:'line 1'}},failure('AccessDeniedException','403: IAM evaluation: explicit-deny'));
  await assert.rejects(readSchema(r.request,region,api),/403: IAM evaluation/);
  r=recorder({body:{status:'SUCCESS',details:''}},failure('NotFoundException','404: gone'));
  await assert.rejects(readSchema(r.request,region,api),/404: gone/);
  r=recorder(failure('NotFoundException','404: GraphQL API was not found.'));
  await assert.rejects(readSchema(r.request,region,api),/404: GraphQL API/);
  for(const body of [{status:'PROCESSING'},{},null,{status:'SUCCESS',details:7}]){
    r=recorder({body});
    await assert.rejects(readSchema(r.request,region,api),/Invalid AWS AppSync schema status/,JSON.stringify(body));
  }
  await assert.rejects(readSchema(recorder().request,region,{...api,id:'../x'}),/Invalid GraphQL API ID/);
});

test('a resolver row is shown only when it belongs to the API and type that were asked for',()=>{
  assert.deepEqual(resolverRow(resolver('order'),api,'Query'),{typeName:'Query',fieldName:'order',dataSource:'none',arn:api.arn+'/types/Query/resolvers/order',language:'VTL'});
  assert.equal(resolverRow(resolver('order',{code:'export function request() {}',runtime:{name:'APPSYNC_JS',runtimeVersion:'1.0.0'}}),api,'Query').language,'APPSYNC_JS');
  for(const changed of [{typeName:'Mutation'},{fieldName:'a b'},{fieldName:undefined},{resolverArn:api.arn+'/types/Mutation/resolvers/order'},
    {resolverArn:'arn:aws:appsync:us-east-1:000000000000:apis/'+'b'.repeat(26)+'/types/Query/resolvers/order'},{kind:'PIPELINE'},{dataSourceName:undefined},{code:7}])
    assert.throws(()=>resolverRow({...resolver('order'),...changed},api,'Query'),/Invalid AWS AppSync resolver/,JSON.stringify(changed));
  assert.throws(()=>resolverRow(null,api,'Query'),/Invalid AWS AppSync resolver/);
  assert.throws(()=>resolverRow(resolver('order'),api,'Mutation'),/Invalid AWS AppSync resolver/);
});

test('ListResolvers is read with the native route and follows each nextToken once',async()=>{
  let r=recorder({body:{resolvers:[resolver('a'),resolver('b')],nextToken:'t1'}},{body:{resolvers:[resolver('c')],nextToken:'t 2'}},{body:{resolvers:[resolver('d')]}});
  const rows=await listResolvers(r.request,region,api,'Query');
  assert.deepEqual(rows.map(row=>row.fieldName),['a','b','c','d']);
  assert.deepEqual(r.calls.map(call=>call.path),['/v1/apis/'+api.id+'/types/Query/resolvers',
    '/v1/apis/'+api.id+'/types/Query/resolvers?nextToken=t1','/v1/apis/'+api.id+'/types/Query/resolvers?nextToken=t%202']);
  assert.ok(r.calls.every(call=>call.method==='GET'&&call.headers['X-Simulator-Region']===region));
  r=recorder({body:{resolvers:[],nextToken:null}});
  assert.deepEqual(await listResolvers(r.request,region,api,'Query'),[]);
  // Eight full pages are the most an API can return; a ninth is refused.
  const page=n=>({body:{resolvers:[resolver('f'+n)],nextToken:'t'+n}});
  r=recorder(...[1,2,3,4,5,6,7].map(page),{body:{resolvers:[resolver('last')]}});
  assert.equal((await listResolvers(r.request,region,api,'Query')).length,8);
  r=recorder(...[1,2,3,4,5,6,7,8].map(page),{body:{resolvers:[resolver('ninth')]}});
  await assert.rejects(listResolvers(r.request,region,api,'Query'),/more resolver pages than an API can hold/);
  for(const [answers,pattern] of [
    [[{body:{resolvers:[resolver('a')],nextToken:'t'}},{body:{resolvers:[resolver('b')],nextToken:'t'}}],/Invalid AWS AppSync resolver list token/],
    [[{body:{resolvers:[],nextToken:'t'}}],/Invalid AWS AppSync resolver list token/],
    [[{body:{resolvers:[resolver('a')],nextToken:''}}],/Invalid AWS AppSync resolver list token/],
    [[{body:{resolvers:[resolver('a')],nextToken:7}}],/Invalid AWS AppSync resolver list token/],
    [[{body:{resolvers:[resolver('a')],nextToken:'t'}},{body:{resolvers:[resolver('a')]}}],/listed a resolver twice/],
    [[{body:{resolvers:[resolver('a',{typeName:'Mutation'})]}}],/Invalid AWS AppSync resolver\./],
    [[{body:{}}],/Invalid AWS AppSync resolver list\./],
    [[failure('AccessDeniedException','403: IAM evaluation: implicitDeny')],/403: IAM evaluation/],
  ]){
    r=recorder(...answers);
    await assert.rejects(listResolvers(r.request,region,api,'Query'),pattern);
  }
  r=recorder();
  await assert.rejects(listResolvers(r.request,region,api,'Qu ery'),/A type name starts with a letter or underscore/);
  assert.equal(r.calls.length,0);
});

test('DeleteResolver uses the listed row and accepts an empty 200 response',async()=>{
  const row=resolverRow(resolver('order'),api,'Query');
  for(const body of ['','{}']){
    const r=recorder({status:200,body});
    await deleteResolver(r.request,region,api,row);
    assert.deepEqual(r.calls.map(call=>[call.method,call.path]),[['DELETE','/v1/apis/'+api.id+'/types/Query/resolvers/order']]);
  }
  await assert.rejects(deleteResolver(recorder({status:202,body:''}).request,region,api,row),/did not confirm the deletion/);
  await assert.rejects(deleteResolver(recorder(failure('NotFoundException','404: Resolver Query.order was not found.')).request,region,api,row),/404: Resolver/);
  for(const changed of [{typeName:'Mutation'},{fieldName:'other'},{fieldName:'a/b'},{arn:api.arn+'/types/Query/resolvers/other'}]){
    const r=recorder();
    await assert.rejects(deleteResolver(r.request,region,api,{...row,...changed}),/Invalid AWS AppSync resolver/,JSON.stringify(changed));
    assert.equal(r.calls.length,0);
  }
  await assert.rejects(deleteResolver(recorder().request,region,api,null),/Invalid AWS AppSync resolver/);
});

test('a load for an earlier selection that resolves last is dropped and aborted',async()=>{
  const loads=sequence(),applied=[],signals=[];
  let finishFirst,finishSecond;
  const first=loads.run(signal=>{signals.push(signal);return new Promise(resolve=>{finishFirst=resolve})},outcome=>applied.push(outcome));
  const second=loads.run(signal=>{signals.push(signal);return new Promise(resolve=>{finishSecond=resolve})},outcome=>applied.push(outcome));
  assert.equal(signals[0].aborted,true);
  assert.equal(signals[1].aborted,false);
  finishSecond(['Mutation rows']);
  await second;
  finishFirst(['Query rows']);
  await first;
  assert.deepEqual(applied,[{value:['Mutation rows']}]);
});

test('a failed earlier load cannot replace the latest result, and the latest failure is reported',async()=>{
  const loads=sequence(),applied=[];
  let failFirst,finishSecond;
  const first=loads.run(()=>new Promise((_,reject)=>{failFirst=reject}),outcome=>applied.push(outcome));
  const second=loads.run(()=>new Promise(resolve=>{finishSecond=resolve}),outcome=>applied.push(outcome));
  finishSecond('latest');
  await second;
  failFirst(Error('old failure'));
  await first;
  assert.deepEqual(applied,[{value:'latest'}]);
  await loads.run(async()=>{throw Error('current failure')},outcome=>applied.push(outcome));
  assert.equal(applied[1].error.message,'current failure');
});

test('stop aborts the load in flight and nothing is applied afterwards',async()=>{
  const loads=sequence(),applied=[];
  let finish,seen;
  const run=loads.run(signal=>{seen=signal;return new Promise(resolve=>{finish=resolve})},outcome=>applied.push(outcome));
  loads.stop();
  assert.equal(seen.aborted,true);
  finish('late');
  await run;
  assert.deepEqual(applied,[]);
  loads.stop();
});
