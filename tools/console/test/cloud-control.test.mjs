import assert from 'node:assert/strict';
import {createRequire} from 'node:module';
import test from 'node:test';
import {fileURLToPath} from 'node:url';
import {build} from 'esbuild';

const require = createRequire(import.meta.url);
const {outputFiles} = await build({
  absWorkingDir:fileURLToPath(new URL('..',import.meta.url)), entryPoints:['src/cloud-control.jsx'],
  bundle:true, platform:'node', format:'cjs', write:false, loader:{'.css':'empty'},
  external:['react','react-dom','react/jsx-runtime'], define:{'process.env.NODE_ENV':'"production"'},
});
const module = {exports:{}};
Function('require','module','exports',outputFiles[0].text)(require,module,module.exports);
const {default:View,cloudControlAvailable,parameterMutation,readParameter,readProgress} = module.exports;
const type = 'AWS::SSM::Parameter';
const name = '/demo/ordinary';
const operations = ['ListResources','GetResource','CreateResource','UpdateResource','DeleteResource',
  'ListResourceRequests','GetResourceRequestStatus','CancelResourceRequest'];

test('a partial descriptor does not offer actions or send requests', () => {
  const model = {model:'cloudcontrol',targetPrefix:'CloudApiService',protocol:'json',jsonVersion:'1.0',operations};
  assert.ok(cloudControlAvailable(model));
  for (const op of operations) assert.equal(cloudControlAvailable({...model,operations:operations.filter(v => v !== op)}),false);
  assert.equal(cloudControlAvailable({...model,jsonVersion:'1.1'}),false);
  const {createElement} = require('react'), {renderToStaticMarkup} = require('react-dom/server');
  const html = renderToStaticMarkup(createElement(View,{request:assert.fail,beginWrite:assert.fail,region:'us-east-1',t:en=>en}));
  for (const label of ['AWS::SSM::Parameter','Create parameter','Resources','Resource requests','SSM parameters']) assert.ok(html.includes(label),label);
  assert.doesNotMatch(html,/Confirm deletion|Edit value/);
});

test('the catalog accepts an operation-only service descriptor and preserves resource defaults', async () => {
  const {outputFiles} = await build({
    absWorkingDir:fileURLToPath(new URL('..',import.meta.url)), bundle:true, platform:'node',format:'cjs',write:false,
    stdin:{contents:"export {catalogResource} from './src/catalog.jsx'",resolveDir:fileURLToPath(new URL('..',import.meta.url))},
    loader:{'.css':'empty'}, external:['react','react-dom','react/jsx-runtime'],define:{'process.env.NODE_ENV':'"production"'},
  });
  const entry={exports:{}};
  Function('require','module','exports',outputFiles[0].text)(require,entry,entry.exports);
  const choose=entry.exports.catalogResource;
  assert.equal(choose({model:'cloudcontrol',resources:null},''),undefined);
  assert.equal(choose(undefined,''),undefined);
  const resources=[{kind:'other'},{kind:'appBlock'}];
  assert.equal(choose({model:'appstream',resources},''),resources[1]);
  assert.equal(choose({model:'example',resources},'appBlock'),resources[1]);
  assert.equal(choose({model:'example',resources},''),resources[0]);
});

test('write inputs serialize desired state and JSON Patch, keep the client token, and retain raw input', () => {
  const value = 'value with\nquotation "日本語" ';
  const create = parameterMutation('CreateResource',name,value,'client-only');
  assert.deepEqual(create,{TypeName:type,ClientToken:'client-only',DesiredState:JSON.stringify({Name:name,Type:'String',Value:value})});
  assert.deepEqual(parameterMutation('UpdateResource',name,value,'edit-only'),{TypeName:type,Identifier:name,
    ClientToken:'edit-only',PatchDocument:JSON.stringify([{op:'replace',path:'/Value',value}])});
  assert.deepEqual(parameterMutation('DeleteResource',name,value,'delete-only'),{TypeName:type,Identifier:name,ClientToken:'delete-only'});
  assert.throws(() => parameterMutation('Arbitrary',name,value,'unused'));
});

test('detail only renders an exact current resource and never reads a list projection as a value', () => {
  const fields = {Name:name,Type:'String',Value:'from real SSM'};
  const result = {TypeName:type,ResourceDescription:{Identifier:name,Properties:JSON.stringify(fields)}};
  assert.deepEqual(readParameter(result,name),{name,value:'from real SSM'});
  assert.throws(() => readParameter(result,'/another'));
  for (const data of [{...fields,Name:'other'}, {...fields,Type:'SecureString'}, {Name:name,Type:'String'}])
    assert.throws(() => readParameter({...result,ResourceDescription:{Identifier:name,Properties:JSON.stringify(data)}},name));
  assert.throws(() => readParameter({TypeName:type,ResourceDescription:{Identifier:name}},name));
});

test('progress uses the service request token; pending, failed, and canceled responses remain distinct', () => {
  const base = {TypeName:type,Operation:'UPDATE',Identifier:name,RequestToken:'real-handle'};
  for (const status of ['PENDING','IN_PROGRESS','SUCCESS','FAILED','CANCEL_IN_PROGRESS','CANCEL_COMPLETE']) {
    const value = {...base,OperationStatus:status};
    assert.deepEqual(readProgress({ProgressEvent:value},'real-handle'),value);
    assert.throws(() => readProgress({ProgressEvent:value},'other-handle'));
  }
  for (const extra of [{RequestToken:''},{TypeName:'another'},{Operation:'UNKNOWN'},{OperationStatus:'SKIPPED'}])
    assert.throws(() => readProgress({ProgressEvent:{...base,OperationStatus:'PENDING',...extra}}));
});
