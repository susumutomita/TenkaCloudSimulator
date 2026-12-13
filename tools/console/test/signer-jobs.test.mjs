import assert from 'node:assert/strict';
import {test} from 'node:test';
import {encodePayload,jobRow,listJobs,revokeJob,revokeProfile,signPayload,signerJobOperations,signerProfile} from '../src/signer-jobs.mjs';

const region='us-east-1';
const arn='arn:aws:signer:us-east-1:000000000000:/signing-profiles/release_notation';
const detail={profileName:'release_notation',arn,profileVersion:'abcdefghij',platformId:'Notation-OCI-SHA384-ECDSA',status:'Active'};
const service={model:'signer',operations:['PutSigningProfile',...signerJobOperations]};
const resource={kind:'signingProfile'};
const profile=signerProfile(service,resource,detail,region);
const job=(id,extra={})=>({jobId:id,profileName:'release_notation',status:'Succeeded',isRevoked:false,createdAt:1795000000.5,signatureExpiresAt:1800000000,...extra});

// A stand-in for the console request function: it records each call and answers from a list.
function recorder(...answers){
  const calls=[];
  const request=async(path,options)=>{
    calls.push({path,...options});
    const answer=answers.shift();
    if(!answer)throw Error('unexpected request '+path);
    if(answer instanceof Error)throw answer;
    const body=typeof answer.body==='string'?answer.body:JSON.stringify(answer.body);
    return {status:answer.status??200,text:async()=>body};
  };
  return {request,calls};
}

test('only a Notation profile of the selected Region with every job operation bound gets the panel',()=>{
  assert.deepEqual(profile,{name:'release_notation',arn,version:'abcdefghij',status:'Active'});
  for(const operation of signerJobOperations)
    assert.equal(signerProfile({...service,operations:service.operations.filter(name=>name!==operation)},resource,detail,region),null,operation);
  assert.equal(signerProfile({...service,model:'acm'},resource,detail,region),null);
  assert.equal(signerProfile(service,{kind:'other'},detail,region),null);
  assert.equal(signerProfile(service,resource,detail,'us-west-2'),null);
  assert.equal(signerProfile(service,resource,null,region),null);
  for(const changed of [{platformId:'AWSLambda-SHA384-ECDSA'},{profileName:'other'},{profileName:'a b'},{profileVersion:'short'},{status:'Gone'},
    {arn:'arn:aws:signer:us-east-1:12:/signing-profiles/release_notation'},{arn:undefined}])
    assert.equal(signerProfile(service,resource,{...detail,...changed},region),null,JSON.stringify(changed));
  assert.equal(signerProfile(service,resource,{...detail,status:'Revoked'},region).status,'Revoked');
});

test('a payload is encoded as UTF-8 base64 within 1 to 4096 bytes',()=>{
  assert.equal(encodePayload('{"a":1}'),btoa('{"a":1}'));
  assert.equal(encodePayload('é'),btoa('Ã©'));
  assert.equal(encodePayload('a'.repeat(4096)).length,5464);
  assert.throws(()=>encodePayload(''),/1 to 4096/);
  assert.throws(()=>encodePayload('a'.repeat(4097)),/1 to 4096/);
  assert.throws(()=>encodePayload('é'.repeat(2049)),/1 to 4096/);
});

test('a job summary must belong to the profile and be a succeeded job',()=>{
  assert.deepEqual(jobRow(job('3f2b8c1e-0000-4000-8000-000000000001'),profile),{id:'3f2b8c1e-0000-4000-8000-000000000001',
    created:new Date(1795000000500).toISOString(),expires:new Date(1800000000000).toISOString(),revoked:false});
  for(const changed of [{jobId:'has space'},{jobId:undefined},{profileName:'other'},{status:'Failed'},{isRevoked:'no'},{createdAt:'now'},{signatureExpiresAt:undefined}])
    assert.throws(()=>jobRow(job('x',changed),profile),/Invalid Signer job summary/,JSON.stringify(changed));
  assert.throws(()=>jobRow(null,profile),/Invalid Signer job summary/);
});

test('ListSigningJobs follows each token once and keeps only this profile',async()=>{
  const {request,calls}=recorder({body:{jobs:[job('a'),job('b',{profileName:'other_profile'})],nextToken:'t1'}},{body:{jobs:[job('c',{isRevoked:true})]}});
  const rows=await listJobs(request,region,profile);
  assert.deepEqual(rows.map(row=>[row.id,row.revoked]),[['a',false],['c',true]]);
  assert.deepEqual(calls.map(call=>call.path),['/signing-jobs?maxResults=25','/signing-jobs?maxResults=25&nextToken=t1']);
  assert.equal(calls[0].headers['X-Simulator-Service'],'signer');
  assert.equal(calls[0].headers['X-Simulator-Region'],region);
  for(const [answers,message] of [
    [[{body:{jobs:[job('a')],nextToken:'t'},},{body:{jobs:[job('b')],nextToken:'t'}}],/Invalid Signer job list token/],
    [[{body:{jobs:[],nextToken:'t'}}],/Invalid Signer job list token/],
    [[{body:{jobs:[job('a'),job('a')]}}],/listed a job twice/],
    [[{body:{}}],/Invalid Signer job list/],
    [[{body:'not json'}],/not JSON/],
    [[{body:'[]'}],/unexpected body/],
    [[{body:{jobs:[job('a',{status:'Failed'})]}}],/Invalid Signer job summary/],
    [[{body:{jobs:[job('a')],nextToken:7}}],/Invalid Signer job list token/]])
    await assert.rejects(listJobs(recorder(...answers).request,region,profile),message);
  await assert.rejects(listJobs(recorder(new Error('HTTP 403')).request,region,profile),/HTTP 403/);
  let n=0;
  const endless=async()=>({text:async()=>JSON.stringify({jobs:[job('p'+(++n))],nextToken:'n'+n})});
  await assert.rejects(listJobs(endless,region,profile),/more job pages/);
});

test('SignPayload sends the profile, the encoded payload and the one payload format',async()=>{
  const {request,calls}=recorder({body:{jobId:'3f2b8c1e-0000-4000-8000-000000000001',jobOwner:'000000000000',signature:'e30='}});
  assert.deepEqual(await signPayload(request,region,profile,'{"x":1}'),{id:'3f2b8c1e-0000-4000-8000-000000000001',signature:'e30='});
  assert.equal(calls[0].method,'POST');
  assert.equal(calls[0].path,'/signing-jobs/with-payload');
  assert.deepEqual(JSON.parse(calls[0].body),{profileName:'release_notation',payload:btoa('{"x":1}'),payloadFormat:'application/vnd.cncf.notary.payload.v1+json'});
  await assert.rejects(signPayload(recorder({body:{jobId:'x'}}).request,region,profile,'p'),/did not return/);
  await assert.rejects(signPayload(recorder({body:{jobId:'bad id',signature:'e30='}}).request,region,profile,'p'),/did not return/);
  await assert.rejects(signPayload(recorder().request,region,profile,''),/1 to 4096/);
});

test('revocations accept an empty body and refuse an empty reason before any request',async()=>{
  const empty=recorder({status:204,body:''},{status:200,body:''},{body:{}});
  await revokeJob(empty.request,region,'3f2b8c1e-0000-4000-8000-000000000001','withdrawn');
  await revokeProfile(empty.request,region,profile,'rotated',1795000000);
  await revokeJob(empty.request,region,'job-2','again');
  assert.deepEqual(empty.calls.map(call=>[call.method,call.path]),[['PUT','/signing-jobs/3f2b8c1e-0000-4000-8000-000000000001/revoke'],
    ['PUT','/signing-profiles/release_notation/revoke'],['PUT','/signing-jobs/job-2/revoke']]);
  assert.deepEqual(JSON.parse(empty.calls[1].body),{profileVersion:'abcdefghij',reason:'rotated',effectiveTime:1795000000});
  const none=recorder();
  await assert.rejects(revokeJob(none.request,region,'job','' ),/reason/);
  await assert.rejects(revokeJob(none.request,region,'job','r'.repeat(501)),/reason/);
  await assert.rejects(revokeJob(none.request,region,'../x','r'),/reason/);
  await assert.rejects(revokeProfile(none.request,region,profile,'',1),/reason/);
  await assert.rejects(revokeProfile(none.request,region,profile,'r',-1),/reason/);
  await assert.rejects(revokeProfile(none.request,region,profile,'r',1.5),/reason/);
  assert.equal(none.calls.length,0);
});
