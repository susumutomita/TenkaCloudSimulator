import assert from 'node:assert/strict';
import {test} from 'node:test';
import {appFabricDestinationOperations,appFabricIngestion,destinationRow,listDestinations} from '../src/appfabric-destinations.mjs';

const region='us-east-1';
const bundle='11111111-1111-4111-8111-111111111111', id='22222222-2222-4222-8222-222222222222';
const arn=`arn:aws:appfabric:us-east-1:000000000000:appbundle/${bundle}/ingestion/${id}`;
const service={model:'appfabric',operations:['CreateIngestion',...appFabricDestinationOperations]};
const ingestion={arn,bundle,id};
const d1=`${arn}/ingestiondestination/33333333-3333-4333-8333-333333333333`;
const d2=`${arn}/ingestiondestination/44444444-4444-4444-8444-444444444444`;
const s3={ingestionArn:arn,arn:d1,processingConfiguration:{auditLog:{schema:'ocsf',format:'json'}},
  destinationConfiguration:{auditLog:{destination:{s3Bucket:{bucketName:'audit',prefix:'okta'}}}}};
const stream={ingestionArn:arn,arn:d2,processingConfiguration:{auditLog:{schema:'raw',format:'parquet'}},
  destinationConfiguration:{auditLog:{destination:{firehoseStream:{streamName:'audit-stream'}}}}};

function recorder(...answers){
  const calls=[];
  const request=async(path,options)=>{
    calls.push({path,...options});
    const answer=answers.shift();
    if(!answer)throw Error('unexpected request '+path);
    if(answer.status)return {ok:false,status:answer.status,json:async()=>{if(answer.broken)throw Error('not json');return answer.body}};
    return {ok:true,status:200,json:async()=>answer};
  };
  return {request,calls};
}

test('only an ingestion of the selected Region with the list operation bound gets the panel',()=>{
  assert.deepEqual(appFabricIngestion(service,{kind:'ingestion'},{arn},region),ingestion);
  assert.equal(appFabricIngestion({...service,operations:['CreateIngestion']},{kind:'ingestion'},{arn},region),null);
  assert.equal(appFabricIngestion({...service,model:'s3'},{kind:'ingestion'},{arn},region),null);
  assert.equal(appFabricIngestion(service,{kind:'appBundle'},{arn},region),null);
  assert.equal(appFabricIngestion(service,{kind:'ingestion'},{arn},'eu-west-1'),null);
  assert.equal(appFabricIngestion(service,{kind:'ingestion'},null,region),null);
  for(const bad of [{arn:undefined},{arn:arn.replace('ingestion/','appauthorization/')},{arn:arn.replace(id,'x')},{arn:arn.replace('000000000000','1')},{arn:arn+'/more'},{arn:arn.replace('appfabric','s3')}])
    assert.equal(appFabricIngestion(service,{kind:'ingestion'},bad,region),null,JSON.stringify(bad));
});

test('rows keep only members of the ingestion they belong to',()=>{
  assert.deepEqual(destinationRow(s3,ingestion),{arn:d1,id:'33333333-3333-4333-8333-333333333333',target:'Amazon S3',name:'audit/okta',schema:'ocsf',format:'json'});
  assert.deepEqual(destinationRow(stream,ingestion),{arn:d2,id:'44444444-4444-4444-8444-444444444444',target:'Amazon Data Firehose',name:'audit-stream',schema:'raw',format:'parquet'});
  assert.equal(destinationRow({arn:d1},ingestion).target,'');
  for(const bad of [null,{},{...s3,arn:'arn:aws:appfabric:us-east-1:000000000000:appbundle/x/ingestion/y/ingestiondestination/z'},{...s3,ingestionArn:'arn:other'},
    {...s3,destinationConfiguration:{auditLog:{destination:{}}}},{...s3,arn:d1+'x'}])
    assert.throws(()=>destinationRow(bad,ingestion),/Invalid AppFabric ingestion destination/,JSON.stringify(bad));
});

test('every page and every destination is read through the owned REST paths',async()=>{
  const {request,calls}=recorder({ingestionDestinations:[{arn:d1}],nextToken:'page-2'},{ingestionDestinations:[{arn:d2}]},{ingestionDestination:s3},{ingestionDestination:stream});
  const rows=await listDestinations(request,region,ingestion,undefined);
  assert.deepEqual(rows.map(row=>row.id),['33333333-3333-4333-8333-333333333333','44444444-4444-4444-8444-444444444444']);
  const base=`/appbundles/${bundle}/ingestions/${id}/ingestiondestinations`;
  assert.deepEqual(calls.map(call=>call.path),[base,base+'?nextToken=page-2',base+'/33333333-3333-4333-8333-333333333333',base+'/44444444-4444-4444-8444-444444444444']);
  for(const call of calls){
    assert.equal(call.method,'GET');assert.equal(call.redirect,'error');
    assert.deepEqual(call.headers,{'X-Simulator-Service':'appfabric','X-Simulator-Region':region});
  }
});

test('an empty ingestion lists nothing and refusals are shown as the service reported them',async()=>{
  assert.deepEqual(await listDestinations(recorder({ingestionDestinations:[]}).request,region,ingestion),[]);
  await assert.rejects(listDestinations(recorder({status:404,body:{message:'The ingestion does not exist.'}}).request,region,ingestion),/The ingestion does not exist\./);
  await assert.rejects(listDestinations(recorder({status:500,broken:true}).request,region,ingestion),/AppFabric returned HTTP 500\./);
  await assert.rejects(listDestinations(recorder({}).request,region,ingestion),/Invalid AppFabric destination list/);
  await assert.rejects(listDestinations(recorder({ingestionDestinations:[{}]}).request,region,ingestion),/Invalid AppFabric ingestion destination/);
  // A repeated, empty or non-string token stops the loop instead of following it.
  await assert.rejects(listDestinations(recorder({ingestionDestinations:[{arn:d1}],nextToken:'a'},{ingestionDestinations:[{arn:d2}],nextToken:'a'}).request,region,ingestion),/Invalid AppFabric page token/);
  await assert.rejects(listDestinations(recorder({ingestionDestinations:[],nextToken:'a'}).request,region,ingestion),/Invalid AppFabric page token/);
  await assert.rejects(listDestinations(recorder({ingestionDestinations:[{arn:d1}],nextToken:7}).request,region,ingestion),/Invalid AppFabric page token/);
  const endless=async()=>({ok:true,status:200,json:async()=>({ingestionDestinations:[{arn:d1}],nextToken:String(Math.random())})});
  await assert.rejects(listDestinations(endless,region,ingestion),/more pages than an ingestion can hold/);
});
