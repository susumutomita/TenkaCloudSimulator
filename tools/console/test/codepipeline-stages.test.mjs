import assert from 'node:assert/strict';
import {test} from 'node:test';
import {codePipelineIdentity,codePipelineStages,codePipelineStagesAvailable} from '../src/codepipeline-stages.mjs';

const listing={name:'nightly@fixture',version:1};
const pipeline={...listing,stages:[
  {name:'Source',actions:[{name:'Fetch',actionTypeId:{owner:'AWS',category:'Source',provider:'S3',version:'1'}}]},
  {name:'Verify',actions:[
    {name:'Compile',actionTypeId:{owner:'AWS',category:'Build',provider:'CodeBuild',version:'1'},runOrder:2},
    {name:'Checks',actionTypeId:{owner:'AWS',category:'Test',provider:'CodeBuild',version:'1'},runOrder:1},
  ]},
]};
const expected=[
  {name:'Source',actions:[{name:'Fetch',category:'Source',provider:'S3',runOrder:null}]},
  {name:'Verify',actions:[
    {name:'Compile',category:'Build',provider:'CodeBuild',runOrder:2},
    {name:'Checks',category:'Test',provider:'CodeBuild',runOrder:1},
  ]},
];

test('only the native regional CodePipeline declaration descriptor enables a summary',()=>{
  const service={model:'codepipeline',serviceId:'CodePipeline',protocol:'json',jsonVersion:'1.1',
    targetPrefix:'CodePipeline_20150709',iamPrefix:'codepipeline',operations:['GetPipeline','ListPipelines']};
  const resource={kind:'pipeline',nameWire:'name',operations:{
    list:{name:'ListPipelines',method:'POST',uri:'/',items:'pipelines',itemName:'name'},
    read:{name:'GetPipeline',method:'POST',uri:'/',wrapper:'pipeline',lookup:'name',lookupKey:'name'},
  }};
  assert.equal(codePipelineStagesAvailable(service,resource),true);
  for(const renamed of [{model:'events'},{global:true},{targetPrefix:'Custom'},
    {operations:['ListPipelines']},{jsonVersion:'1.0'}]){
    assert.equal(codePipelineStagesAvailable({...service,...renamed},resource),false);
  }
  assert.equal(codePipelineStagesAvailable(service,{...resource,kind:'other'}),false);
  assert.equal(codePipelineStagesAvailable(service,{...resource,operations:{...resource.operations,read:{...resource.operations.read,wrapper:'other'}}}),false);
  assert.equal(codePipelineStagesAvailable(service,null),false);
});

test('the view uses stored stage/action order and explicit optional run order',()=>{
  const record=structuredClone(pipeline);
  Object.assign(record.stages[1].actions[0],{commands:['unused-fixture'],configuration:{k:'unused-fixture'},
    environmentVariables:[{name:'unused',value:'unused-fixture'}],outputArtifacts:[{name:'unused'}],roleArn:'unused-fixture'});
  record.stages[1].onSuccess={state:'IGNORED'};
  assert.deepEqual(codePipelineStages(record,{...listing,stageCount:999}),expected);
  assert.equal(record.stages[1].actions[0].runOrder,2);
});

test('selection identity keeps only validated name and version, with no reference to the listed row',()=>{
  const row={...listing,executionMode:'PARALLEL',other:{unused:'native list data'}};
  assert.deepEqual(codePipelineIdentity(row),listing);
  assert.notEqual(codePipelineIdentity(row),row);
  assert.equal(codePipelineIdentity({...row,version:0}),null);
  assert.equal(codePipelineIdentity({...row,name:'nightly\n'}),null);
});

test('a different name or version, a partial page and malformed selection are rejected',()=>{
  for(const target of [undefined,[],{name:listing.name},{...listing,name:'different'},
    {...listing,name:'nightly@fixture\n'},{...listing,version:'1'},{...listing,version:2}]){
    assert.equal(codePipelineStages(pipeline,target),null);
  }
  for(const result of [undefined,[],listing,{...pipeline,stages:pipeline.stages.slice(0,1)},
    {pipeline},{...pipeline,name:'different'}]){
    assert.equal(codePipelineStages(result,listing),null);
  }
});

test('an unreadable required field or invalid saved run order rejects the entire summary',()=>{
  for(const mutate of [
    record=>record.stages.push(record.stages[0]),
    record=>record.stages[1].actions.push(record.stages[1].actions[0]),
    record=>{record.stages[1].actions=[];},
    record=>{record.stages[0].name='Source\n';},
    record=>{record.stages[0].actions[0].actionTypeId.category='Build';},
    record=>{record.stages[1].actions[0].actionTypeId.owner='ThirdParty';},
    record=>{record.stages[1].actions[0].actionTypeId.provider={value:'CodeBuild'};},
    record=>{delete record.stages[1].actions[0].actionTypeId.version;},
    ...[0,1000,-1,'2',null,{},false].map(value=>record=>{record.stages[1].actions[0].runOrder=value;}),
  ]){
    const record=structuredClone(pipeline);mutate(record);
    assert.equal(codePipelineStages(record,listing),null);
  }
});
