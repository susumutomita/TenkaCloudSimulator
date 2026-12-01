import assert from 'node:assert/strict';
import {test} from 'node:test';
import {appHostingSourceIdentity,appHostingSourceParent,savedAppHostingSource} from '../src/gcp-apphosting-source.mjs';

const project='tenkacloud-local',location='us-central1',parent='projects/'+project+'/locations/'+location;
const path='/_simulator/v1/catalog/gcp',endpoint='/_simulator/providers/gcp/firebaseapphosting/';
const route='v1/projects/{projectsId}/locations/{locationsId}/backends';
const read='projects.locations.backends.get',list='projects.locations.backends.list';
const collection={id:'backends',schema:'Backend',methods:{
  list:{id:list,httpMethod:'GET',path:route,items:'backends'},
  get:{id:read,httpMethod:'GET',path:route+'/{backendsId}'},
}};
const api={name:'firebaseapphosting',version:'v1',scope:'location',endpoint,methods:[read,list]};
const identity={name:parent+'/backends/local-app',uid:'fixture-identity'};
const repository='projects/12345/locations/l/connections/connection/gitRepositoryLinks/repo.V1%2F+value@fixture';

test('the exact local regional Backend list/get pair admits the source view',()=>{
  assert.equal(appHostingSourceParent(project,location,api,collection,path),parent);
  for(const invalid of [
    [project,'global',api,collection,path],['other/project',location,api,collection,path],
    [project,location,{...api,endpoint:'https://firebaseapphosting.googleapis.com/'},collection,path],
    [project,location,{...api,methods:[list]},collection,path],
    [project,location,api,{...collection,shortName:true},path],
    [project,location,api,{...collection,methods:{...collection.methods,get:{...collection.methods.get,path:route+'/{backendsId}:getIamPolicy'}}},path],
    [project,location,api,collection,'/_simulator/v1/catalog/other'],
  ])assert.equal(appHostingSourceParent(...invalid),null);
});

test('the listed identity is canonical, regional and has no retained native row',()=>{
  const input={...identity,serviceAccount:'not a projected member',codebase:{repository:'unused'}};
  assert.deepEqual(appHostingSourceIdentity(parent,input),identity);
  assert.notEqual(appHostingSourceIdentity(parent,input),input);
  for(const invalid of [null,{}, {...identity,uid:''},{...identity,uid:7},
    {...identity,name:identity.name.replace(location,'europe-west1')},
    {...identity,name:identity.name+'/other'},
    {...identity,name:parent+'/backends/local-app\n'},
  ])assert.equal(appHostingSourceIdentity(parent,invalid),null);
});

test('only the same native name and UID may supply an allowlisted literal projection',()=>{
  const resource={...identity,codebase:{repository,
    rootDirectory:'apps/文庫 & <sample>',ignored:'not a projected member'},environment:'unrelated'};
  const expected={kind:'saved',repository:resource.codebase.repository,rootDirectory:resource.codebase.rootDirectory};
  assert.deepEqual(savedAppHostingSource(identity,resource),expected);
  for(const bad of [null,{...resource,uid:'new-incarnation'},{...resource,name:parent+'/backends/other'},{response:resource,done:true}]){
    assert.equal(savedAppHostingSource(identity,bad),null);
  }
});

test('missing codebase or directory stays missing, with no implicit root or partial invalid data',()=>{
  assert.deepEqual(savedAppHostingSource(identity,identity),{kind:'unset'});
  assert.deepEqual(savedAppHostingSource(identity,{...identity,codebase:{repository}}),
    {kind:'saved',repository,rootDirectory:null});
  assert.deepEqual(savedAppHostingSource(identity,{...identity,codebase:{repository,rootDirectory:''}}),
    {kind:'saved',repository,rootDirectory:''});
  for(const codebase of [null,{},[],{rootDirectory:'/'},{repository:5},{repository,rootDirectory:null}]) {
    assert.deepEqual(savedAppHostingSource(identity,{...identity,codebase}),{kind:'malformed'});
  }
});

test('Developer Connect references stay literal; malformed or non-resource strings are not projected',()=>{
  for(const allowed of [repository,repository+"-._~%!$&'()*+,;=@"]){
    assert.deepEqual(savedAppHostingSource(identity,{...identity,codebase:{repository:allowed}}),
      {kind:'saved',repository:allowed,rootDirectory:null});
  }
  for(const invalid of ['',repository+'\n',repository+'/extra',repository.replace('/l/','//'),
    repository.replace('/gitRepositoryLinks/','/repositories/'),
    'https://fixture-user:placeholder@example.invalid/repository','git@example.invalid:fixture/repository']){
    assert.deepEqual(savedAppHostingSource(identity,{...identity,codebase:{repository:invalid,rootDirectory:'kept in raw only'}}),
      {kind:'malformed'});
  }
});
