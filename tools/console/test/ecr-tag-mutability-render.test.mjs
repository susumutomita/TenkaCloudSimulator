import assert from 'node:assert/strict';
import {createRequire} from 'node:module';
import test from 'node:test';
import {fileURLToPath} from 'node:url';
import {build} from 'esbuild';

// Compile only the isolated view in memory. SSR confirms admission and the
// unverified initial screen; this is not a browser or backend test.
const require = createRequire(import.meta.url);
const {outputFiles} = await build({
  absWorkingDir:fileURLToPath(new URL('..',import.meta.url)),
  entryPoints:['src/ecr-tag-mutability.jsx'], bundle:true, platform:'node', format:'cjs', write:false,
  loader:{'.css':'empty'}, external:['react','react-dom','react/jsx-runtime'], define:{'process.env.NODE_ENV':'"production"'},
});
const module = {exports:{}};
Function('require','module','exports',outputFiles[0].text)(require,module,module.exports);
const {default:View} = module.exports;
const {createElement} = require('react'), {renderToStaticMarkup} = require('react-dom/server');
const region = 'us-east-1', principal = 'simulator-admin';
const props = {
  region, principal, authenticationRequired:true, origin:'http://127.0.0.1:47011',
  capabilities:{identitySelection:true, principal, regions:[region], services:{catalog:{
    descriptors:'/_simulator/v1/catalog/aws', ecrTagMutabilityProfile:'conditional-v1', services:[{model:'ecr',serviceId:'ECR',protocol:'json',operations:8}],
  }}},
  repository:{repositoryName:'test/repo',registryId:'000000000000',
    repositoryArn:'arn:aws:ecr:us-east-1:000000000000:repository/test/repo',createdAt:1795980000,imageTagMutability:'IMMUTABLE'},
  request:() => assert.fail('SSR must not issue a native request'),
  settingsRequest:() => assert.fail('SSR must not select a private revision'),
  acquireWrite:() => assert.fail('SSR must not obtain a write lease'),
};
const render = changes => renderToStaticMarkup(createElement(View,{...props,...changes}));

test('the real leaf markup defers edits until native read and hides outside signed regional authority', () => {
  const markup = render({});
  assert.match(markup,/Image tag immutability/);
  assert.match(markup,/Refresh tag settings/);
  assert.match(markup,/Reading tag settings/);
  assert.match(markup,/does not push or pull images/);
  assert.doesNotMatch(markup,/Edit image tag immutability|Setting saved and verified|>Immutable<|<form/);
  for (const invalid of [
    {request:null}, {settingsRequest:null}, {principal:'reader'}, {region:'us-west-2'}, {authenticationRequired:false},
    {capabilities:{...props.capabilities,consoleScope:{region}}},
    {capabilities:{...props.capabilities,services:{catalog:{...props.capabilities.services.catalog,ecrTagMutabilityProfile:undefined}}}},
    {repository:{...props.repository,repositoryArn:'arn:aws:ecr:us-west-2:000000000000:repository/test/repo'}},
    {origin:'https://example.com'},
  ]) assert.equal(render(invalid),'');
});
