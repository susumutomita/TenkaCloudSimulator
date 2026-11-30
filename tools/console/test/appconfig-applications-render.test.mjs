import assert from 'node:assert/strict';
import {createRequire} from 'node:module';
import {fileURLToPath} from 'node:url';
import test from 'node:test';
import {build} from 'esbuild';

// This compiles only the view in memory and renders actual Cloudscape labels.
// Browser effects and native IO are deliberately excluded from this check.
const require = createRequire(import.meta.url);
const {outputFiles} = await build({
  absWorkingDir:fileURLToPath(new URL('..', import.meta.url)),
  entryPoints:['src/appconfig-applications.jsx'], bundle:true, platform:'node', format:'cjs', write:false,
  loader:{'.css':'empty'}, external:['react','react-dom','react/jsx-runtime'], define:{'process.env.NODE_ENV':'"production"'},
});
const module = {exports:{}};
Function('require','module','exports',outputFiles[0].text)(require,module,module.exports);
const {default:View} = module.exports;
const {createElement} = require('react'), {renderToStaticMarkup} = require('react-dom/server');
const region = 'us-west-2';
const props = {
  capabilities:{principal:'', identitySelection:true, regions:[region], services:{catalog:{
    descriptors:'/_simulator/v1/catalog/aws', services:[{model:'appconfig', serviceId:'AppConfig', protocol:'rest-json', operations:23}],
  }}},
  authenticationRequired:true, principal:'simulator-admin', region, origin:'http://127.0.0.1:49088',
  request:() => assert.fail('SSR must not issue a native request'),
};
const render = changes => renderToStaticMarkup(createElement(View,{...props,...changes}));

test('the actual AppConfig view distinguishes readonly loading from unavailable restricted routes', () => {
  const owner = render({});
  assert.match(owner,/>AppConfig applications</);
  assert.match(owner,/us-west-2/);
  assert.match(owner,/Read-only local definitions/);
  assert.match(owner,/Loading AppConfig data/);
  assert.match(owner,/Refresh applications/);
  assert.doesNotMatch(owner,/No applications in this Region|>Start deployment<|>Create application<|>Delete application<|<form/);
  for (const changes of [
    {principal:'selected-exercise-actor'},
    {authenticationRequired:false},
    {capabilities:{...props.capabilities, identitySelection:false}},
    {capabilities:{...props.capabilities, consoleScope:{parameterName:'/assigned', region}}},
    {region:'us-east-1'},
  ]) {
    const refused = render(changes);
    assert.match(refused,/AppConfig applications unavailable/);
    assert.doesNotMatch(refused,/Refresh applications|Loading AppConfig data|No applications in this Region|<table/);
  }
});
