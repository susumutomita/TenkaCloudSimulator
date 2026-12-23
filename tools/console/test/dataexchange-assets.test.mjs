import assert from 'node:assert/strict';
import {test} from 'node:test';
import {readFileSync} from 'node:fs';
import {createRequire} from 'node:module';
import {dataExchangeAvailable, dataExchangeCall, dataExchangeOperations, exportJob, importJob, listAssets, listJobs, runJob} from '../src/dataexchange-assets.mjs';

const region = 'us-east-1';
const id = n => String(n).padStart(32, 'a');
const ids = {dataSet: id(1), revision: id(2)};

function server(...answers) {
  const calls = [];
  const request = async (path, options) => {
    calls.push({path, ...options});
    const answer = answers.shift();
    if (!answer) throw Error('unexpected request ' + path);
    const text = answer.text ?? (answer.body === undefined ? '' : JSON.stringify(answer.body));
    return {ok: (answer.status || 200) < 400, status: answer.status || 200, text: async () => text};
  };
  return {request, calls};
}
const asset = (n, name) => ({Id: id(n), Name: name, AssetDetails: {S3SnapshotAsset: {Size: 4}}});
const job = (n, State, extra = {}) => ({Id: id(n), State, Type: 'IMPORT_ASSETS_FROM_S3', CreatedAt: '2026-11-06T12:00:00.000Z', ...extra});

test('the panel needs every asset and job operation bound on the Data Exchange model', () => {
  const service = {model: 'dataexchange', operations: [...dataExchangeOperations, 'GetJob']};
  assert.equal(dataExchangeAvailable(service), true);
  for (const operation of dataExchangeOperations)
    assert.equal(dataExchangeAvailable({...service, operations: service.operations.filter(name => name !== operation)}), false, operation);
  assert.equal(dataExchangeAvailable({...service, model: 's3'}), false);
});

test('asset and job lists follow every NextToken and keep the API order', async () => {
  const {request, calls} = server({body: {Assets: [asset(3, 'b')], NextToken: 'one'}}, {body: {Assets: [asset(4, 'a')]}},
    {body: {Jobs: [job(5, 'COMPLETED')], NextToken: 'two'}}, {body: {Jobs: [job(6, 'ERROR', {Errors: [{Code: 'ACCESS_DENIED_EXCEPTION', Message: 'no'}]})]}});
  const assets = await listAssets(request, region, ids);
  assert.deepEqual(assets.map(a => a.name), ['b', 'a']);
  assert.equal(calls[1].path, '/v1/data-sets/' + ids.dataSet + '/revisions/' + ids.revision + '/assets?nextToken=one');
  const jobs = await listJobs(request, region, ids);
  assert.deepEqual(jobs.map(j => j.state), ['COMPLETED', 'ERROR']);
  assert.equal(jobs[1].errors[0], 'ACCESS_DENIED_EXCEPTION: no');
  assert.ok(calls[2].path.startsWith('/v1/jobs?dataSetId=' + ids.dataSet + '&revisionId=' + ids.revision));
  assert.equal(calls[3].path.endsWith('nextToken=two'), true);
  assert.equal(calls[0].headers['X-Simulator-Service'], 'dataexchange');
});

test('a repeated token, a non-list body and a bad row are refused', async () => {
  await assert.rejects(listAssets(server({body: {Assets: [asset(3, 'b')], NextToken: 'x'}}, {body: {Assets: [asset(4, 'a')], NextToken: 'x'}}).request, region, ids), /page token/);
  await assert.rejects(listAssets(server({body: {Assets: 'nope'}}).request, region, ids), /Invalid Data Exchange list/);
  await assert.rejects(listAssets(server({body: {Assets: [{Id: 'short', Name: 'x'}]}}).request, region, ids), /Invalid Data Exchange asset/);
  await assert.rejects(listJobs(server({body: {Jobs: [job(5, 'RUNNING')]}}).request, region, ids), /Invalid Data Exchange job/);
});

test('an empty 202 or 204 answer is a success and an error shows the service message', async () => {
  const {request} = server({status: 204}, {status: 202, text: ''}, {status: 404, body: {Message: 'The asset does not exist in this Region.'}}, {status: 500, text: 'plain'}, {text: '[]'});
  assert.deepEqual(await dataExchangeCall(request, region, 'DELETE', '/v1/x'), {});
  assert.deepEqual(await dataExchangeCall(request, region, 'PATCH', '/v1/x'), {});
  await assert.rejects(dataExchangeCall(request, region, 'GET', '/v1/x'), /does not exist in this Region/);
  await assert.rejects(dataExchangeCall(request, region, 'GET', '/v1/x'), /HTTP 500/);
  await assert.rejects(dataExchangeCall(request, region, 'GET', '/v1/x'), /Invalid Data Exchange response/);
});

test('import and export bodies match the SDK shape and runJob creates, starts and reads the job', async () => {
  assert.deepEqual(importJob(ids, 'src', 'k').Details.ImportAssetsFromS3.AssetSources, [{Bucket: 'src', Key: 'k'}]);
  assert.deepEqual(exportJob(ids, id(3), 'dst', '').Details.ExportAssetsToS3.AssetDestinations, [{AssetId: id(3), Bucket: 'dst'}]);
  assert.equal(exportJob(ids, id(3), 'dst', 'out').Details.ExportAssetsToS3.AssetDestinations[0].Key, 'out');
  const {request, calls} = server({status: 201, body: job(7, 'WAITING')}, {status: 202}, {body: job(7, 'COMPLETED')});
  const done = await runJob(request, region, importJob(ids, 'src', 'k'));
  assert.equal(done.state, 'COMPLETED');
  assert.deepEqual(calls.map(c => c.method), ['POST', 'PATCH', 'GET']);
  assert.equal(JSON.parse(calls[0].body).Type, 'IMPORT_ASSETS_FROM_S3');
});

// The panel is compiled from its JSX and driven through a small hook runtime
// that reruns an effect when its dependencies change, so selections and clicks
// run the panel's own handlers and effects. It is not a browser test.
async function panel(request) {
  const {transformSync} = createRequire(import.meta.url)('esbuild');
  const code = transformSync(readFileSync(new URL('../src/dataexchange-assets.jsx', import.meta.url), 'utf8'), {loader: 'jsx', format: 'cjs', target: 'es2022'}).code;
  const helpers = await import('../src/dataexchange-assets.mjs');
  const slots = [], effects = [];
  let cursor = 0;
  const same = (a, b) => a && b && a.length === b.length && a.every((x, i) => Object.is(x, b[i]));
  const react = {
    createElement: (type, props, ...children) => ({type, props: {...props, children: children.flat(Infinity)}}),
    useState(initial) { const i = cursor++; if (!slots[i]) slots[i] = {value: initial}; return [slots[i].value, v => { slots[i].value = typeof v === 'function' ? v(slots[i].value) : v; }]; },
    useRef(value) { const i = cursor++; return slots[i] || (slots[i] = {current: value}); },
    useCallback(fn, deps) { const i = cursor++; if (!slots[i] || !same(slots[i].deps, deps)) slots[i] = {deps, fn}; return slots[i].fn; },
    useEffect(fn, deps) { const i = cursor++; if (!slots[i] || !same(slots[i].deps, deps)) { const old = slots[i]; slots[i] = {deps, cleanup: old?.cleanup}; effects.push(() => { old?.cleanup?.(); slots[i].cleanup = fn(); }); } },
  };
  const module = {exports: {}};
  Function('require', 'module', 'exports', code)(name => {
    if (name === 'react') return react;
    if (name === './dataexchange-assets.mjs') return helpers;
    if (name === './i18n.jsx') return {useLocale: () => ({t: english => english})};
    if (name === './selectable-table.jsx') return {__esModule: true, default: 'table'};
    assert.match(name, /^@cloudscape-design\/components\/[a-z-]+$/);
    return {__esModule: true, default: name.split('/').pop()};
  }, module, module.exports);
  const render = () => { let tree; for (let pass = 0; pass < 5; pass++) { cursor = 0; tree = module.exports.default({region, request, onPending: () => {}}); if (!effects.length) break; for (const effect of effects.splice(0)) effect(); } return tree; };
  const settle = async () => { for (let i = 0; i < 12; i++) { await new Promise(resolve => setImmediate(resolve)); render(); } };
  const walk = (node, out) => {
    if (Array.isArray(node)) node.forEach(item => walk(item, out));
    else if (node && typeof node === 'object' && 'props' in node) { out.push(node); for (const value of Object.values(node.props)) walk(value, out); }
    return out;
  };
  const nodes = () => walk(render(), []);
  const select = label => nodes().find(n => n.type === 'form-field' && n.props.label === label).props.children.find(n => n?.type === 'select');
  await settle();
  return {
    options: label => select(label).props.options.map(o => o.value),
    alerts: () => nodes().filter(n => n.type === 'alert').map(n => n.props.children.join('')),
    async choose(label, value) { select(label).props.onChange({detail: {selectedOption: {value}}}); await settle(); },
    async refresh() { nodes().find(n => n.type === 'button' && n.props.iconName === 'refresh').props.onClick(); await settle(); },
    assets: () => nodes().find(n => n.type === 'table')?.props.items.map(a => a.name),
    settle,
  };
}

// A Data Exchange double: each answer waits a turn and honours the abort
// signal as fetch does; a path in held waits until it is released.
function dataExchange(state) {
  const sent = [], held = new Map();
  const request = async (path, options) => {
    sent.push(path);
    await new Promise(resolve => setImmediate(resolve));
    if (held.has(path)) await held.get(path).promise;
    if (options.signal?.aborted) throw Object.assign(Error('The operation was aborted.'), {name: 'AbortError'});
    const [route] = path.split('?');
    const parts = route.split('/');
    let body;
    if (route === '/v1/data-sets') body = {DataSets: state.dataSets.map(n => ({Id: id(n), Name: 'set ' + n, AssetType: 'S3_SNAPSHOT'}))};
    else if (parts.length === 5 && parts[4] === 'revisions') body = {Revisions: (state.revisions[parts[3]] || []).map(n => ({Id: id(n), Finalized: false}))};
    else if (parts.length === 7 && parts[6] === 'assets' && (state.revisions[parts[3]] || []).some(n => id(n) === parts[5])) {
      if (state.fail?.includes(parts[5])) return {ok: false, status: 500, text: async () => JSON.stringify({message: 'assets of ' + parts[5] + ' failed'})};
      body = {Assets: [asset(9, 'asset of ' + parts[5].slice(-2))]};
    } else if (route === '/v1/jobs') body = {Jobs: []};
    else return {ok: false, status: 404, text: async () => JSON.stringify({message: 'Not found: ' + route})};
    return {ok: true, status: 200, text: async () => JSON.stringify(body)};
  };
  const hold = path => { let release; held.set(path, {promise: new Promise(resolve => { release = resolve; })}); return () => { held.delete(path); release(); }; };
  return {request, sent, hold};
}

test('switching data sets with a revision chosen lists the new revisions and asks nothing of the old revision', async () => {
  const api = dataExchange({dataSets: [1, 2], revisions: {[id(1)]: [11], [id(2)]: [12]}});
  const ui = await panel(api.request);
  await ui.choose('Data set', id(1));
  await ui.choose('Revision', id(11));
  assert.deepEqual(ui.assets(), ['asset of ' + id(11).slice(-2)]);
  api.sent.splice(0);
  await ui.choose('Data set', id(2));
  assert.deepEqual(ui.options('Revision'), [id(12)]);
  assert.deepEqual(api.sent, ['/v1/data-sets/' + id(2) + '/revisions']);
  assert.deepEqual(ui.alerts(), []);
});

test('refreshing with a revision chosen reloads the data sets as well as the assets', async () => {
  const state = {dataSets: [1], revisions: {[id(1)]: [11]}};
  const api = dataExchange(state);
  const ui = await panel(api.request);
  await ui.choose('Data set', id(1));
  await ui.choose('Revision', id(11));
  state.dataSets = [1, 3];
  api.sent.splice(0);
  await ui.refresh();
  assert.deepEqual(ui.options('Data set'), [id(1), id(3)]);
  assert.deepEqual(api.sent.sort(), ['/v1/data-sets', '/v1/data-sets/' + id(1) + '/revisions/' + id(11) + '/assets', '/v1/jobs?dataSetId=' + id(1) + '&revisionId=' + id(11)].sort());
  assert.deepEqual(ui.assets(), ['asset of ' + id(11).slice(-2)]);
  assert.deepEqual(ui.alerts(), []);
});

test('a failure of assets still loading for the previous data set is not shown', async () => {
  const api = dataExchange({dataSets: [1, 2], revisions: {[id(1)]: [11], [id(2)]: [12]}, fail: [id(11)]});
  const ui = await panel(api.request);
  await ui.choose('Data set', id(1));
  const release = api.hold('/v1/data-sets/' + id(1) + '/revisions/' + id(11) + '/assets');
  await ui.choose('Revision', id(11));
  await ui.choose('Data set', id(2));
  release();
  await ui.settle();
  assert.deepEqual(ui.alerts(), []);
  assert.deepEqual(ui.options('Revision'), [id(12)]);
});
