import assert from 'node:assert/strict';
import {test} from 'node:test';
import {listVersions,serverlessRepoApplication,serverlessRepoVersionOperations,versionRow} from '../src/serverlessrepo-versions.mjs';

const region='us-east-1';
const id='arn:aws:serverlessrepo:us-east-1:000000000000:applications/my-app';
const application={id,name:'my-app'};
const service={model:'serverlessrepo',operations:['CreateApplication',...serverlessRepoVersionOperations]};
const detail={applicationId:id,name:'my-app'};
const item=(version,extra={})=>({applicationId:id,semanticVersion:version,creationTime:'2026-11-06T12:00:00Z',...extra});

function recorder(...answers){
  const calls=[];
  const request=async(path,options)=>{
    calls.push({path,...options});
    const answer=answers.shift();
    if(!answer)throw Error('unexpected request '+path);
    const status=answer.status||200;
    return {ok:status<400,status,text:async()=>answer.raw!==undefined?answer.raw:JSON.stringify(answer.body??answer)};
  };
  return {request,calls};
}

test('only an application of the selected Region with the version operation bound gets the panel',()=>{
  assert.deepEqual(serverlessRepoApplication(service,{kind:'application'},detail,region),application);
  assert.equal(serverlessRepoApplication({...service,operations:['CreateApplication']},{kind:'application'},detail,region),null);
  assert.equal(serverlessRepoApplication({...service,model:'s3'},{kind:'application'},detail,region),null);
  assert.equal(serverlessRepoApplication(service,{kind:'policy'},detail,region),null);
  assert.equal(serverlessRepoApplication(service,{kind:'application'},detail,'us-west-2'),null);
  assert.equal(serverlessRepoApplication(service,{kind:'application'},null,region),null);
  for(const changed of [{name:'other'},{applicationId:id+'/x'},{applicationId:'arn:aws:s3:us-east-1:000000000000:applications/my-app'},{applicationId:undefined}])
    assert.equal(serverlessRepoApplication(service,{kind:'application'},{...detail,...changed},region),null,JSON.stringify(changed));
});

test('version rows keep only checked members of the requested application',()=>{
  assert.deepEqual(versionRow(application,item('1.0.0',{sourceCodeUrl:'https://example.invalid/s'})),{version:'1.0.0',created:'2026-11-06T12:00:00Z',source:'https://example.invalid/s'});
  assert.equal(versionRow(application,item('2.0.0-beta.1')).source,'');
  for(const changed of [{semanticVersion:'1.0'},{semanticVersion:'01.0.0'},{applicationId:id+'x'},{creationTime:''},{sourceCodeUrl:7}])
    assert.throws(()=>versionRow(application,{...item('1.0.0'),...changed}),/Invalid application version/,JSON.stringify(changed));
  assert.throws(()=>versionRow(application,null),/Invalid application version/);
});

test('every page of ListApplicationVersions is read once with the native query name',async()=>{
  const {request,calls}=recorder({versions:[item('1.0.0')],nextToken:'t 1'},{versions:[item('1.1.0')]});
  const rows=await listVersions(request,region,application);
  assert.deepEqual(rows.map(row=>row.version),['1.0.0','1.1.0']);
  const path='/applications/'+encodeURIComponent(id)+'/versions';
  assert.equal(calls[0].path,path);
  assert.equal(calls[1].path,path+'?nextToken=t%201');
  assert.equal(calls[0].headers['X-Simulator-Service'],'serverlessrepo');
  assert.equal(calls[0].headers['X-Simulator-Region'],region);
});

test('a repeated, empty or oversized page chain is refused',async()=>{
  await assert.rejects(listVersions(recorder({versions:[item('1.0.0')],nextToken:'t'},{versions:[item('1.1.0')],nextToken:'t'}).request,region,application),/page token/);
  await assert.rejects(listVersions(recorder({versions:[],nextToken:'t'}).request,region,application),/page token/);
  await assert.rejects(listVersions(recorder({versions:[item('1.0.0')],nextToken:7}).request,region,application),/page token/);
  await assert.rejects(listVersions(recorder({}).request,region,application),/Invalid application version list/);
  const endless=[];for(let i=0;i<8;i++)endless.push({versions:[item('1.'+i+'.0')],nextToken:'t'+i});
  await assert.rejects(listVersions(recorder(...endless).request,region,application),/more pages/);
});

test('an API error is reported as the service sent it and an empty 204 body is never a list',async()=>{
  await assert.rejects(listVersions(recorder({status:403,body:{message:'IAM evaluation: explicit-deny'}}).request,region,application),/IAM evaluation: explicit-deny/);
  await assert.rejects(listVersions(recorder({status:404,body:{}}).request,region,application),/HTTP 404/);
  await assert.rejects(listVersions(recorder({status:500,raw:'not json'}).request,region,application),/HTTP 500/);
  await assert.rejects(listVersions(recorder({status:204,raw:''}).request,region,application),/Invalid application version list/);
});
