import assert from 'node:assert/strict';
import test from 'node:test';
import {editions, fabricOperations, fetchPage, headers, instanceTypes, listPath, networkBody, nextPage, nodeBody, parseBody, send}
  from '../src/managedblockchain-fabric.mjs';

const reply = (status, body) => ({ok: status < 400, status, text: async () => body === undefined ? '' : JSON.stringify(body)});

test('an empty response body parses to an empty object', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody('{"a":1}'), {a: 1});
});

test('list paths carry the token and filters and the first page carries none', () => {
  assert.equal(listPath('/networks', ''), '/networks');
  assert.equal(listPath('/networks', 'abc'), '/networks?nextToken=abc');
  assert.equal(listPath('/networks/n-1/nodes', 'abc', {memberId: 'm-1'}), '/networks/n-1/nodes?memberId=m-1&nextToken=abc');
});

test('Next twice stores each returned token at the following page index', async () => {
  const calls = [];
  const pages = {'': {Networks: [{Id: 'n-1'}], NextToken: 't1'}, t1: {Networks: [{Id: 'n-2'}], NextToken: 't2'}, t2: {Networks: [{Id: 'n-3'}]}};
  const request = async (path, init) => {
    calls.push([path, init.headers['X-Simulator-Service'], init.headers['X-Simulator-Region']]);
    const token = new URL('http://x' + path).searchParams.get('nextToken') || '';
    return reply(200, pages[token]);
  };
  let tokens = [''], index = 0, seen = [];
  for (let step = 0; step < 3; step++) {
    const page = await fetchPage(request, 'us-east-1', '/networks', 'Networks', tokens[index], {});
    seen.push(...page.items.map(item => item.Id));
    tokens = nextPage(tokens, index, page.next);
    if (page.next) index++;
  }
  assert.deepEqual(seen, ['n-1', 'n-2', 'n-3']);
  assert.deepEqual(tokens, ['', 't1', 't2']);
  assert.deepEqual(calls.map(call => call[0]), ['/networks', '/networks?nextToken=t1', '/networks?nextToken=t2']);
  assert.ok(calls.every(call => call[1] === 'managedblockchain' && call[2] === 'us-east-1'));
  // Going back keeps the earlier tokens and drops the later ones.
  assert.deepEqual(nextPage(['', 't1', 't2'], 0, 'u1'), ['', 'u1']);
});

test('a failed list reports the service message, not an empty table', async () => {
  const request = async () => reply(400, {Message: 'bad token'});
  await assert.rejects(fetchPage(request, 'us-east-1', '/networks', 'Networks', 'x', {}), /bad token/);
});

test('a delete that answers with no body succeeds', async () => {
  const request = async () => reply(200);
  assert.deepEqual(await send(request, 'us-east-1', '/networks/n-1/members/m-1', 'DELETE'), {});
  const failing = async () => reply(404, {message: 'The member does not exist.'});
  await assert.rejects(send(failing, 'us-east-1', '/networks/n-1/members/m-1', 'DELETE'), /does not exist/);
});

test('request bodies use the official members and the pinned editions', () => {
  const body = networkBody({token: 'k', name: ' net ', version: '2.2', edition: 'STANDARD', member: ' org1 ', username: 'admin', password: 'x'});
  assert.equal(body.Name, 'net');
  assert.equal(body.MemberConfiguration.Name, 'org1');
  assert.equal(body.FrameworkConfiguration.Fabric.Edition, 'STANDARD');
  assert.equal(body.Framework, 'HYPERLEDGER_FABRIC');
  assert.deepEqual(nodeBody({token: 'k', member: 'm-1', instanceType: 'bc.t3.small'}), {ClientRequestToken: 'k', MemberId: 'm-1', NodeConfiguration: {InstanceType: 'bc.t3.small'}});
  assert.deepEqual([...editions], ['STARTER', 'STANDARD']);
  assert.deepEqual([...instanceTypes.STARTER], ['bc.t3.small', 'bc.t3.medium']);
  assert.equal(headers('eu-west-1')['X-Simulator-Region'], 'eu-west-1');
  assert.ok(fabricOperations.includes('ListNetworks'));
});

// The panel is compiled from its JSX and driven through a small hook runtime
// that reruns an effect when its dependencies change, so selections and clicks
// run the panel's own handlers. It is not a browser test.
async function panel(request) {
  const {readFileSync} = await import('node:fs');
  const {createRequire} = await import('node:module');
  const {transformSync} = createRequire(import.meta.url)('esbuild');
  const code = transformSync(readFileSync(new URL('../src/managedblockchain-fabric.jsx', import.meta.url), 'utf8'), {loader: 'jsx', format: 'cjs', target: 'es2022'}).code;
  const helpers = await import('../src/managedblockchain-fabric.mjs');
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
    if (name === './managedblockchain-fabric.mjs') return helpers;
    if (name === './i18n.jsx') return {useLocale: () => ({t: english => english})};
    assert.match(name, /^@cloudscape-design\/components\/[a-z-]+$/);
    return {__esModule: true, default: name.split('/').pop()};
  }, module, module.exports);
  const onPending = () => {};
  const render = () => { let tree; for (let pass = 0; pass < 5; pass++) { cursor = 0; tree = module.exports.default({region: 'us-east-1', request, onPending}); if (!effects.length) break; for (const effect of effects.splice(0)) effect(); } return tree; };
  const settle = async () => { for (let i = 0; i < 12; i++) { await new Promise(resolve => setImmediate(resolve)); render(); } };
  const walk = (node, out) => {
    if (Array.isArray(node)) node.forEach(item => walk(item, out));
    else if (node && typeof node === 'object' && 'props' in node) { out.push(node); for (const value of Object.values(node.props)) walk(value, out); }
    return out;
  };
  const nodes = () => walk(render(), []);
  const tables = () => nodes().filter(n => n.type === 'table');
  await settle();
  return {
    async choose(id) { tables().find(t => t.props.selectionType === 'single').props.onSelectionChange({detail: {selectedItems: [{Id: id}]}}); await settle(); },
    member: () => nodes().filter(n => n.type === 'box').map(n => n.props.children.join('')).find(text => text.includes('(m-')),
    nodeTable: () => tables().find(t => t.props.selectionType !== 'single'),
    settle,
  };
}

// A Managed Blockchain double: each answer waits a turn and honours the abort
// signal as fetch does; a path in held waits until it is released. With late,
// a held answer arrives even after its request was aborted.
function blockchain(late = false) {
  const sent = [], held = new Map();
  const network = id => ({Id: 'n-' + id, Name: 'net ' + id, FrameworkVersion: '2.2', Status: 'AVAILABLE'});
  const request = async (path, init) => {
    sent.push(init.method + ' ' + path);
    await new Promise(resolve => setImmediate(resolve));
    const wasHeld = held.has(path);
    if (wasHeld) await held.get(path).promise;
    if (init.signal?.aborted && !(late && wasHeld)) throw Object.assign(Error('The operation was aborted.'), {name: 'AbortError'});
    const [route, query] = path.split('?');
    const parts = route.split('/');
    let body;
    if (init.method === 'DELETE') body = undefined;
    else if (route === '/networks') body = {Networks: [network('a'), network('b')]};
    else if (parts.length === 3) body = {Network: {...network(parts[2].slice(2)), FrameworkAttributes: {Fabric: {Edition: 'STARTER'}}}};
    else if (parts[3] === 'members') body = {Members: [{Id: 'm-' + parts[2].slice(2), Name: 'member ' + parts[2].slice(2), Status: 'AVAILABLE'}]};
    else if (parts[3] === 'nodes' && query === 'memberId=m-' + parts[2].slice(2)) body = {Nodes: [{Id: 'nd-' + parts[2].slice(2), InstanceType: 'bc.t3.small', Status: 'AVAILABLE'}]};
    else return {ok: false, status: 404, text: async () => JSON.stringify({message: 'Not found: ' + path})};
    return {ok: true, status: 200, text: async () => body === undefined ? '' : JSON.stringify(body)};
  };
  const hold = path => { let release; held.set(path, {promise: new Promise(resolve => { release = resolve; })}); return () => { held.delete(path); release(); }; };
  return {request, sent, hold};
}

for (const late of [false, true]) test('a member list still loading for the previous network never fills the tables of the chosen one' + (late ? ', even if it answers after the abort' : ''), async () => {
  const api = blockchain(late);
  const ui = await panel(api.request);
  const release = api.hold('/networks/n-a/members');
  await ui.choose('n-a');
  await ui.choose('n-b');
  release();
  await ui.settle();
  assert.equal(ui.member(), 'member b (m-b) AVAILABLE');
  const table = ui.nodeTable();
  assert.deepEqual(table.props.items.map(n => n.Id), ['nd-b']);
  // The node's delete action names the chosen network and its member only.
  api.sent.splice(0);
  table.props.columnDefinitions.find(c => c.id === 'delete').cell(table.props.items[0]).props.onClick();
  await ui.settle();
  assert.equal(api.sent[0], 'DELETE /networks/n-b/nodes/nd-b?memberId=m-b');
});
