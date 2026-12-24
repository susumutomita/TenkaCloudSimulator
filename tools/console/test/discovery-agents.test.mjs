import assert from 'node:assert/strict';
import {createRequire} from 'node:module';
import {fileURLToPath} from 'node:url';
import test from 'node:test';
import {build} from 'esbuild';

// This compiles only the panel in memory. Browser effects are not covered.
const require = createRequire(import.meta.url);
const {outputFiles} = await build({
  absWorkingDir:fileURLToPath(new URL('..', import.meta.url)),
  entryPoints:['src/migration-hub.jsx'], bundle:true, platform:'node', format:'cjs', write:false,
  loader:{'.css':'empty'}, external:['react','react-dom','react/jsx-runtime'], define:{'process.env.NODE_ENV':'"production"'},
});
const module = {exports:{}};
Function('require','module','exports',outputFiles[0].text)(require,module,module.exports);
const {default:MigrationHub, collectedServers} = module.exports;

test('collected servers are described in calls of at most 100 and imported ones are left out', async () => {
  const server = i => ({'server.configurationId':'d-server-'+i, 'server.hostName':'host-'+i, ...(i && {'server.agentId':'o-1'})});
  const described = [];
  const servers = await collectedServers(async (service,op,input) => {
    if (op==='ListConfigurations') return input.nextToken ? {configurations:[server(101)]} : {configurations:Array.from({length:101},(_,i)=>server(i)), nextToken:'more'};
    described.push(input.configurationIds.length);
    return {configurations:input.configurationIds.map(id=>({...server(Number(id.slice(9))), 'server.networkInterfaceInfo':'[{"ipAddress":"10.0.0.5"},{"ipAddress":"fd00::5"}]'}))};
  });
  assert.deepEqual(described,[100,1]);
  assert.equal(servers.length,101);
  assert.deepEqual(servers[0],{id:'d-server-1', name:'host-1', agent:'o-1', addresses:'10.0.0.5, fd00::5'});
});

test('the Discovery panel shows agents and collected servers next to the imports', () => {
  const {createElement} = require('react'), {renderToStaticMarkup} = require('react-dom/server');
  const page = renderToStaticMarkup(createElement(MigrationHub,{region:'us-east-1', discovery:true, t:text=>text, request:()=>assert.fail('SSR sends no request')}));
  for (const text of ['Inventory imports','Agents and collected servers','Last heartbeat','Source agent']) assert.ok(page.includes(text),text);
});
