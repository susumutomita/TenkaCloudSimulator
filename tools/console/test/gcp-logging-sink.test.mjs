import test from 'node:test';
import assert from 'node:assert/strict';
import {loggingSinkMatches,loggingSinkName,projectLoggingSinkScope,savedLoggingSink} from '../src/gcp-logging-sink.mjs';

const project='logging-local', parent='projects/'+project, name='Saved.Sink_1';
const api={name:'logging',version:'v2',scope:'project',endpoint:'/_simulator/providers/gcp/logging/'};
const collection={id:'sinks',schema:'LogSink',shortName:true,methods:{
  list:{id:'projects.sinks.list',httpMethod:'GET',path:'v2/projects/{projectsId}/sinks',items:'sinks'},
  get:{id:'projects.sinks.get',httpMethod:'GET',path:'v2/projects/{projectsId}/sinks/{sinksId}'},
}};

test('sink detail is offered only for the bound project-scoped native list/GET pair',()=>{
  assert.equal(projectLoggingSinkScope(project,api,collection),parent);
  for(const bad of ['123456','another project',project+'/other',undefined])
    assert.equal(projectLoggingSinkScope(bad,api,collection),'');
  for(const bad of [{...api,version:'v1'},{...api,endpoint:'https://example.invalid/'},{...api,scope:'organization'}])
    assert.equal(projectLoggingSinkScope(project,bad,collection),'');
  for(const bad of [{...collection,shortName:false},{...collection,id:'exclusions'},{...collection,implicit:'children'},
    {...collection,methods:{...collection.methods,get:undefined}},
    {...collection,methods:{...collection.methods,get:{...collection.methods.get,httpMethod:'POST'}}}])
    assert.equal(projectLoggingSinkScope(project,api,bad),'');
});

test('the selected sink ID is exact and any additional resource name must agree',()=>{
  assert.ok(loggingSinkName(name));
  for(const bad of ['.first','first/child','𝕊ink','Sink'+'a'.repeat(97),'',undefined])assert.ok(!loggingSinkName(bad));
  assert.equal(loggingSinkMatches({name},parent,name),true);
  assert.equal(loggingSinkMatches({name,resourceName:parent+'/sinks/'+name},parent,name),true);
  assert.equal(loggingSinkMatches({name,resourceName:'projects/other-project/sinks/'+name},parent,name),false);
  assert.equal(loggingSinkMatches({name:name.toLowerCase()},parent,name),false);
  assert.equal(loggingSinkMatches({name},'',name),false);
});

test('ordinary saved declaration preserves literal values, order, empty and omitted settings',()=>{
  const data={destination:'logging.googleapis.com/projects/example',description:'',
    filter:'severity>=ERROR\ntextPayload:"<example>"',disabled:false,
    includeChildren:true,writerIdentity:'not a rendering source',
    exclusions:[{name:'silent',filter:'severity=DEBUG',disabled:true},
      {name:'silent',description:'',filter:'severity=INFO'}]};
  const got=savedLoggingSink(data);
  assert.deepEqual(got,{destination:data.destination,description:'',filter:data.filter,disabled:false,
    exclusions:[{name:'silent',description:undefined,filter:'severity=DEBUG',disabled:true},
      {name:'silent',description:'',filter:'severity=INFO',disabled:undefined}]});
  assert.deepEqual(savedLoggingSink({destination:''}),{destination:'',description:undefined,filter:undefined,disabled:undefined,exclusions:[]});
  assert.notEqual(got.exclusions,data.exclusions);
});

test('bad typed data cannot produce a partial configuration or a false empty summary',()=>{
  for(const shape of [null,undefined,[],{}, {destination:5}, {destination:'d',filter:42},
    {destination:'d',description:null},{destination:'d',disabled:'false'},{destination:'d',exclusions:null},
    {destination:'d',exclusions:[{filter:'x'},{filter:false}]},{destination:'d',exclusions:[{filter:'x',disabled:0}]},
    {destination:'d',exclusions:[null]},{destination:'d',exclusions:[{}]}])assert.equal(savedLoggingSink(shape),null);
});
