import assert from 'node:assert/strict';
import {test} from 'node:test';
import {glacierJobOperations,glacierVault,jobRow,listJobs,parseInventory,readInventory,readVault,startInventoryJob} from '../src/glacier-jobs.mjs';

const region='us-east-1';
const vault={name:'records.2026',arn:'arn:aws:glacier:us-east-1:000000000000:vaults/records.2026'};
const service={model:'glacier',operations:['CreateVault',...glacierJobOperations]};
const resource={kind:'vault'};
const detail={VaultName:vault.name,VaultARN:vault.arn,CreationDate:'2026-12-01T00:00:00Z',NumberOfArchives:0,SizeInBytes:0};
const jobId='J'.repeat(92),archiveId='A'.repeat(138),hash='0f'.repeat(32);
const running={JobId:jobId,VaultARN:vault.arn,Action:'InventoryRetrieval',StatusCode:'InProgress',Completed:false,
  CreationDate:'2026-12-01T00:00:00.000Z',CompletionDate:null,InventoryRetrievalParameters:{Format:'JSON'}};
const done={...running,StatusCode:'Succeeded',Completed:true,CompletionDate:'2026-12-01T00:00:05.000Z',InventorySizeInBytes:120};
const retrieval={JobId:'R'.repeat(92),VaultARN:vault.arn,Action:'ArchiveRetrieval',StatusCode:'Succeeded',Completed:true,
  CreationDate:'2026-12-01T00:00:00.000Z',CompletionDate:'2026-12-01T00:00:02.000Z',ArchiveId:archiveId,JobDescription:'fetch'};
const inventory={VaultARN:vault.arn,InventoryDate:'2026-12-01T00:00:00.000Z',ArchiveList:[
  {ArchiveId:archiveId,ArchiveDescription:'ledger <2026>',CreationDate:'2026-11-30T10:00:00.000Z',Size:7,SHA256TreeHash:hash},
  {ArchiveId:'B'.repeat(138),ArchiveDescription:'',CreationDate:'2026-11-30T11:00:00.000Z',Size:5,SHA256TreeHash:hash},
]};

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
    return {status:answer.status??200,headers:new Headers(answer.headers??{}),json:async()=>JSON.parse(body),text:async()=>body};
  };
  return {request,calls};
}

test('only a vault of the selected Region with every job operation bound gets the panel',()=>{
  assert.deepEqual(glacierVault(service,resource,detail,region),vault);
  for(const operation of glacierJobOperations)
    assert.equal(glacierVault({...service,operations:service.operations.filter(name=>name!==operation)},resource,detail,region),null,operation);
  assert.equal(glacierVault({...service,model:'s3'},resource,detail,region),null);
  assert.equal(glacierVault(service,{kind:'dataRetrievalPolicy'},detail,region),null);
  assert.equal(glacierVault(service,resource,detail,'us-west-2'),null);
  assert.equal(glacierVault(service,resource,null,region),null);
  for(const changed of [{VaultName:'other'},{VaultName:'a/b',VaultARN:'arn:aws:glacier:us-east-1:000000000000:vaults/a/b'},
    {VaultARN:'arn:aws:s3:us-east-1:000000000000:vaults/records.2026'},{VaultARN:'arn:aws:glacier:us-east-1:12:vaults/records.2026'},{VaultARN:undefined}])
    assert.equal(glacierVault(service,resource,{...detail,...changed},region),null,JSON.stringify(changed));
});

test('a job row shows the inventory button only for a succeeded inventory-retrieval job',()=>{
  assert.deepEqual(jobRow(running,vault),{id:jobId,inventory:true,status:'InProgress',created:running.CreationDate,completed:'',description:'',archive:'',inventoryReady:false});
  assert.equal(jobRow(done,vault).inventoryReady,true);
  assert.deepEqual(jobRow(retrieval,vault),{id:retrieval.JobId,inventory:false,status:'Succeeded',created:retrieval.CreationDate,
    completed:retrieval.CompletionDate,description:'fetch',archive:archiveId,inventoryReady:false});
  for(const changed of [{JobId:'has space'},{JobId:undefined},{VaultARN:vault.arn+'-other'},{Action:'Select'},{StatusCode:'Unknown'},
    {Completed:'true'},{CreationDate:undefined},{Completed:false},{CompletionDate:null},{StatusCode:'InProgress'}])
    assert.throws(()=>jobRow({...done,...changed},vault),/Invalid Glacier job description/,JSON.stringify(changed));
  assert.throws(()=>jobRow(null,vault),/Invalid Glacier job description/);
});

test('ListJobs is read with the native route and follows each marker once',async()=>{
  const {request,calls}=recorder({body:{JobList:[retrieval],Marker:'next page'}},{body:{JobList:[done],Marker:null}});
  const signal=new AbortController().signal;
  const rows=await listJobs(request,region,vault,signal);
  assert.deepEqual(rows.map(row=>row.id),[retrieval.JobId,jobId]);
  assert.deepEqual(calls.map(call=>[call.method,call.path]),[['GET','/-/vaults/records.2026/jobs'],['GET','/-/vaults/records.2026/jobs?marker=next%20page']]);
  for(const call of calls){
    assert.deepEqual(call.headers,{'X-Simulator-Service':'glacier','X-Simulator-Region':region});
    assert.equal(call.signal,signal);
    assert.equal(call.body,undefined);
  }
  assert.deepEqual(await listJobs(recorder({body:{JobList:[]}}).request,region,vault),[]);
});

test('a job list that repeats a job or a marker, or never ends, is refused',async()=>{
  await assert.rejects(listJobs(recorder({body:{JobList:[done,done]}}).request,region,vault),/listed a job twice/);
  await assert.rejects(listJobs(recorder({body:{JobList:[done],Marker:'m'}},{body:{JobList:[retrieval],Marker:'m'}}).request,region,vault),/Invalid Glacier job list marker/);
  await assert.rejects(listJobs(recorder({body:{JobList:[],Marker:'m'}}).request,region,vault),/Invalid Glacier job list marker/);
  await assert.rejects(listJobs(recorder({body:{JobList:[done],Marker:7}}).request,region,vault),/Invalid Glacier job list marker/);
  await assert.rejects(listJobs(recorder({body:{Jobs:[]}}).request,region,vault),/Invalid Glacier job list/);
  const pages=[1,2,3,4].map(n=>({body:{JobList:[{...done,JobId:'J'+n}],Marker:'m'+n}}));
  await assert.rejects(listJobs(recorder(...pages).request,region,vault),/more job pages than a vault can hold/);
  await assert.rejects(listJobs(recorder(Error('403: denied')).request,region,vault),/403: denied/);
  await assert.rejects(listJobs(recorder().request,region,{name:'../x',arn:vault.arn}),/Invalid vault name/);
});

test('starting an inventory job sends only the job type and needs the accepted job ID',async()=>{
  const {request,calls}=recorder({status:202,headers:{'x-amz-job-id':jobId},body:''});
  assert.equal(await startInventoryJob(request,region,vault),jobId);
  assert.equal(calls.length,1);
  assert.equal(calls[0].method,'POST');
  assert.equal(calls[0].path,'/-/vaults/records.2026/jobs');
  assert.equal(calls[0].body,'{"Type":"inventory-retrieval"}');
  assert.deepEqual(calls[0].headers,{'X-Simulator-Service':'glacier','X-Simulator-Region':region,'Content-Type':'application/json'});
  await assert.rejects(startInventoryJob(recorder({status:200,headers:{'x-amz-job-id':jobId},body:''}).request,region,vault),/did not confirm/);
  await assert.rejects(startInventoryJob(recorder({status:202,body:''}).request,region,vault),/did not confirm/);
  await assert.rejects(startInventoryJob(recorder({status:202,headers:{'x-amz-job-id':'two words'},body:''}).request,region,vault),/did not confirm/);
});

test('an inventory is shown only when it is complete JSON for the same vault',async()=>{
  const parsed=parseInventory(JSON.stringify(inventory),vault);
  assert.deepEqual(parsed,{date:inventory.InventoryDate,bytes:12,archives:[
    {id:archiveId,description:'ledger <2026>',created:'2026-11-30T10:00:00.000Z',size:7,hash},
    {id:'B'.repeat(138),description:'',created:'2026-11-30T11:00:00.000Z',size:5,hash}]});
  assert.deepEqual(parseInventory(JSON.stringify({...inventory,ArchiveList:[]}),vault),{date:inventory.InventoryDate,archives:[],bytes:0});
  assert.throws(()=>parseInventory('ArchiveId,Size',vault),/not JSON/);
  const first=inventory.ArchiveList[0];
  for(const changed of [{VaultARN:vault.arn+'x'},{InventoryDate:''},{ArchiveList:{}},{ArchiveList:[first,first]},{ArchiveList:[null]},
    ...[{ArchiveId:'a b'},{ArchiveDescription:null},{CreationDate:1},{Size:0},{Size:1.5},{Size:'7'},{SHA256TreeHash:'0F'.repeat(32)},{SHA256TreeHash:'00'}]
      .map(member=>({ArchiveList:[{...first,...member}]}))])
    assert.throws(()=>parseInventory(JSON.stringify({...inventory,...changed}),vault),/Invalid Glacier vault inventory/,JSON.stringify(changed));
  assert.throws(()=>parseInventory('null',vault),/Invalid Glacier vault inventory/);

  const {request,calls}=recorder({body:inventory});
  assert.deepEqual(await readInventory(request,region,vault,jobId),parsed);
  assert.deepEqual([calls[0].method,calls[0].path],['GET','/-/vaults/records.2026/jobs/'+jobId+'/output']);
  await assert.rejects(readInventory(recorder({status:206,body:inventory}).request,region,vault,jobId),/partial inventory/);
  await assert.rejects(readInventory(recorder().request,region,vault,'../output'),/Invalid Glacier job ID/);
});

test('the vault is read again only as the same vault',async()=>{
  const latest={...detail,LastInventoryDate:'2026-12-01T00:00:00.000Z',NumberOfArchives:2,SizeInBytes:12};
  const {request,calls}=recorder({body:latest});
  assert.deepEqual(await readVault(request,region,vault),latest);
  assert.deepEqual([calls[0].method,calls[0].path],['GET','/-/vaults/records.2026']);
  await assert.rejects(readVault(recorder({body:{...latest,VaultARN:vault.arn+'2'}}).request,region,vault),/different vault/);
  await assert.rejects(readVault(recorder({body:{...latest,VaultName:'other'}}).request,region,vault),/different vault/);
  await assert.rejects(readVault(recorder().request,region,{name:'a b',arn:vault.arn}),/Invalid vault name/);
});
