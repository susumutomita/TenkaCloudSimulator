import assert from 'node:assert/strict';
import {test} from 'node:test';
import {codeArtifactPackageOperations,codeArtifactRepository,listPackages,listVersions,packageRow,versionRow} from '../src/codeartifact-packages.mjs';

const region='us-east-1';
const repository={name:'app-repo',domain:'my-domain',arn:'arn:aws:codeartifact:us-east-1:000000000000:repository/my-domain/app-repo'};
const service={model:'codeartifact',operations:['CreateDomain',...codeArtifactPackageOperations]};
const detail={name:repository.name,domainName:repository.domain,arn:repository.arn};
const pkg={format:'generic',namespace:'ns',package:'tool'};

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

test('only a repository of the selected Region with the package operations bound gets the panel',()=>{
  assert.deepEqual(codeArtifactRepository(service,{kind:'repository'},detail,region),repository);
  for(const operation of codeArtifactPackageOperations)
    assert.equal(codeArtifactRepository({...service,operations:service.operations.filter(name=>name!==operation)},{kind:'repository'},detail,region),null,operation);
  assert.equal(codeArtifactRepository({...service,model:'s3'},{kind:'repository'},detail,region),null);
  assert.equal(codeArtifactRepository(service,{kind:'domain'},detail,region),null);
  assert.equal(codeArtifactRepository(service,{kind:'repository'},detail,'us-west-2'),null);
  assert.equal(codeArtifactRepository(service,{kind:'repository'},null,region),null);
  for(const changed of [{name:'x'},{domainName:'other-domain'},{name:'a/b'},{domainName:'Bad_Domain'},{arn:'arn:aws:s3:us-east-1:000000000000:repository/my-domain/app-repo'},{arn:undefined}])
    assert.equal(codeArtifactRepository(service,{kind:'repository'},{...detail,...changed},region),null,JSON.stringify(changed));
});

test('package and version rows keep only checked members',()=>{
  assert.deepEqual(packageRow(pkg),{key:'ns/tool',namespace:'ns',name:'tool'});
  for(const changed of [{format:'npm'},{namespace:'a/b'},{package:''},{package:undefined}])
    assert.throws(()=>packageRow({...pkg,...changed}),/Invalid CodeArtifact package/,JSON.stringify(changed));
  assert.throws(()=>packageRow(null),/Invalid CodeArtifact package/);
  const version={version:'1.0.0',status:'Published',revision:'abc'};
  assert.deepEqual(versionRow(version),version);
  for(const changed of [{status:'Deleted'},{version:'a b'},{revision:''}])
    assert.throws(()=>versionRow({...version,...changed}),/Invalid CodeArtifact package version/,JSON.stringify(changed));
  assert.throws(()=>versionRow(undefined),/Invalid CodeArtifact package version/);
});

test('every page of ListPackages is read once with the native query names',async()=>{
  const {request,calls}=recorder({packages:[pkg],nextToken:'t1'},{packages:[{...pkg,package:'other'}]});
  const rows=await listPackages(request,region,repository);
  assert.deepEqual(rows.map(row=>row.name),['tool','other']);
  assert.equal(calls[0].path,'/v1/packages?domain=my-domain&repository=app-repo');
  assert.equal(calls[1].path,'/v1/packages?domain=my-domain&repository=app-repo&next-token=t1');
  assert.equal(calls[0].method,'POST');
  assert.equal(calls[0].headers['X-Simulator-Service'],'codeartifact');
  assert.equal(calls[0].headers['X-Simulator-Region'],region);
});

test('a repeated, empty or oversized page chain is refused',async()=>{
  await assert.rejects(listPackages(recorder({packages:[pkg],nextToken:'t'},{packages:[pkg],nextToken:'t'}).request,region,repository),/page token/);
  await assert.rejects(listPackages(recorder({packages:[],nextToken:'t'}).request,region,repository),/page token/);
  await assert.rejects(listPackages(recorder({packages:[pkg],nextToken:7}).request,region,repository),/page token/);
  await assert.rejects(listPackages(recorder({}).request,region,repository),/Invalid CodeArtifact list/);
  const endless=[];for(let i=0;i<25;i++)endless.push({packages:[pkg],nextToken:'t'+i});
  await assert.rejects(listPackages(recorder(...endless).request,region,repository),/more pages/);
});

test('versions are listed for the selected generic package',async()=>{
  const {request,calls}=recorder({versions:[{version:'2',status:'Published',revision:'r2'},{version:'1',status:'Archived',revision:'r1'}]});
  const rows=await listVersions(request,region,repository,{namespace:'ns',name:'tool'});
  assert.deepEqual(rows.map(row=>row.version+':'+row.status),['2:Published','1:Archived']);
  assert.equal(calls[0].path,'/v1/package/versions?domain=my-domain&repository=app-repo&format=generic&namespace=ns&package=tool');
});

test('an API error is reported as the service sent it',async()=>{
  await assert.rejects(listPackages(recorder({status:403,body:{message:'IAM evaluation: explicit-deny'}}).request,region,repository),/IAM evaluation: explicit-deny/);
  await assert.rejects(listVersions(recorder({status:404,body:{}}).request,region,repository,{namespace:'ns',name:'tool'}),/HTTP 404/);
  await assert.rejects(listPackages(recorder({status:500,broken:true}).request,region,repository),/HTTP 500/);
});
