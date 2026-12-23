import assert from 'node:assert/strict';
import {test} from 'node:test';
import {a2iTime, currentToken, firstPager, flowRequest, listFlows, loopCall, loopDetail, loopPage, loopRequest, nextPager, parseBody,
  previousPager, startInput} from '../src/a2i-human-loops.mjs';

const flowArn = 'arn:aws:sagemaker:us-east-1:000000000000:flow-definition/review';
const respond = (status, text) => async () => ({ok: status < 400, status, text: async () => text});

test('flow definitions are listed with the SageMaker JSON target and loops with the runtime REST paths', () => {
  const flows = flowRequest('ap-northeast-1', 't1');
  assert.equal(flows.options.headers['X-Amz-Target'], 'SageMaker.ListFlowDefinitions');
  assert.equal(flows.options.headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.equal(flows.options.body, '{"NextToken":"t1"}');
  assert.equal(flowRequest('us-east-1').options.body, '{}');
  const list = loopRequest('ListHumanLoops', 'us-east-1', {FlowDefinitionArn: flowArn, NextToken: 'n/1'});
  assert.equal(list.options.method, 'GET');
  assert.equal(list.options.headers['X-Simulator-Service'], 'sagemaker');
  assert.deepEqual(Object.fromEntries(new URL(list.path, 'http://x').searchParams), {FlowDefinitionArn: flowArn, MaxResults: '20', NextToken: 'n/1'});
  assert.equal(new URL(loopRequest('ListHumanLoops', 'us-east-1', {FlowDefinitionArn: flowArn}).path, 'http://x').searchParams.has('NextToken'), false);
  assert.deepEqual([loopRequest('DescribeHumanLoop', 'us-east-1', {HumanLoopName: 'a-1'}).path, loopRequest('DeleteHumanLoop', 'us-east-1', {HumanLoopName: 'a-1'}).options.method],
    ['/human-loops/a-1', 'DELETE']);
  const stop = loopRequest('StopHumanLoop', 'us-east-1', {HumanLoopName: 'a-1'});
  assert.deepEqual([stop.path, stop.options.method, stop.options.body], ['/human-loops/stop', 'POST', '{"HumanLoopName":"a-1"}']);
  assert.throws(() => loopRequest('UpdateHumanLoop', 'us-east-1', {}));
});

test('an empty or 204 body is an empty object and a failure carries the service code', async () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody(' \n'), {});
  assert.throws(() => parseBody('[1]'));
  assert.deepEqual(await loopCall(respond(204, ''), 'us-east-1', 'StopHumanLoop', {HumanLoopName: 'a'}), {});
  assert.deepEqual(await loopCall(respond(200, ''), 'us-east-1', 'DeleteHumanLoop', {HumanLoopName: 'a'}), {});
  await assert.rejects(loopCall(respond(409, '{"__type":"ConflictException","message":"exists"}'), 'us-east-1', 'StartHumanLoop', {}),
    error => error.message === 'exists' && error.code === 'ConflictException');
  await assert.rejects(loopCall(respond(500, ''), 'us-east-1', 'DescribeHumanLoop', {HumanLoopName: 'a'}), /HTTP 500/);
});

test('flow definitions follow NextToken from a tokenless request and stop at their bound', async () => {
  const sent = [];
  const pages = {'': {FlowDefinitionSummaries: [{FlowDefinitionArn: 'f1', FlowDefinitionName: 'one'}], NextToken: 't1'}, t1: {FlowDefinitionSummaries: [{FlowDefinitionArn: 'f2'}]}};
  const request = async (_, options) => { const token = JSON.parse(options.body).NextToken; sent.push(token); return {ok: true, status: 200, text: async () => JSON.stringify(pages[token ?? ''])}; };
  const result = await listFlows(request, 'us-east-1');
  assert.deepEqual(sent, [undefined, 't1']);
  assert.deepEqual(result, {flows: [{arn: 'f1', name: 'one', status: ''}, {arn: 'f2', name: '', status: ''}], truncated: false});
  const endless = async () => ({ok: true, status: 200, text: async () => '{"FlowDefinitionSummaries":[],"NextToken":"again"}'});
  assert.equal((await listFlows(endless, 'us-east-1', undefined, 3)).truncated, true);
  await assert.rejects(listFlows(respond(200, '{}'), 'us-east-1'), /Invalid flow definition list/);
});

test('loop pages, details and times read the wire shapes', () => {
  assert.throws(() => loopPage({}), /Invalid human loop list/);
  assert.deepEqual(loopPage({HumanLoopSummaries: [{HumanLoopName: 'a', HumanLoopStatus: 'InProgress', CreationTime: '2026-12-01T12:00:00Z'}], NextToken: ''}),
    {items: [{name: 'a', status: 'InProgress', created: '2026-12-01T12:00:00.000Z'}], next: undefined});
  assert.equal(a2iTime(Date.UTC(2026, 11, 1) / 1000), '2026-12-01T00:00:00.000Z');
  assert.equal(a2iTime('later'), '');
  assert.equal(a2iTime(-1), '');
  assert.equal(loopDetail({HumanLoopOutput: {OutputS3Uri: 's3://b/k/output.json'}}).output, 's3://b/k/output.json');
  assert.equal(loopDetail({}).output, '');
});

test('a start needs a valid loop name and one JSON value', () => {
  assert.deepEqual(startInput(flowArn, ' review--1 ', '{"a":1}'), {input: {HumanLoopName: 'review--1', FlowDefinitionArn: flowArn, HumanLoopInput: {InputContent: '{"a":1}'}}});
  for (const name of ['', 'Upper', '-lead', 'trail-', 'a_b', 'x'.repeat(64)]) assert.deepEqual(startInput(flowArn, name, '{}'), {error: 'name'}, name);
  assert.deepEqual(startInput(flowArn, 'ok', '{'), {error: 'input'});
});

test('the pager starts tokenless, stores each token at the next index and goes back', () => {
  let pager = firstPager();
  assert.equal(currentToken(pager), undefined);
  pager = nextPager(pager, 'n1');
  pager = nextPager(pager, 'n2');
  assert.deepEqual([pager.index, pager.tokens], [2, [undefined, 'n1', 'n2']]);
  assert.equal(nextPager(pager, undefined), pager);
  pager = previousPager(pager);
  assert.equal(currentToken(pager), 'n1');
  assert.deepEqual(previousPager(firstPager()), firstPager());
});

// The panel is compiled from its JSX and rendered by a small keyed runtime:
// function components keep their hooks per position and key, an element whose
// key changes is a new instance (its effects are cleaned up), and effects rerun
// when their dependencies change. It is not a browser test.
async function panel(request) {
  const {readFileSync} = await import('node:fs');
  const {createRequire} = await import('node:module');
  const {transformSync} = createRequire(import.meta.url)('esbuild');
  const code = transformSync(readFileSync(new URL('../src/a2i-human-loops.jsx', import.meta.url), 'utf8'), {loader: 'jsx', format: 'cjs', target: 'es2022'}).code;
  const helpers = await import('../src/a2i-human-loops.mjs');
  const instances = new Map();
  let current = null, effects = [];
  const same = (a, b) => a && b && a.length === b.length && a.every((x, i) => Object.is(x, b[i]));
  const slot = init => { const i = current.cursor++; if (!(i in current.slots)) current.slots[i] = init(); return current.slots[i]; };
  const react = {
    createElement: (type, props, ...children) => ({type, key: props?.key, props: {...props, children: children.flat(Infinity)}}),
    useState(initial) { const s = slot(() => ({value: initial})); return [s.value, v => { s.value = typeof v === 'function' ? v(s.value) : v; }]; },
    useRef(value) { return slot(() => ({current: value})); },
    useEffect(fn, deps) {
      const s = slot(() => ({}));
      if (!s.ran || !same(s.deps, deps)) { s.ran = true; s.deps = deps; effects.push(() => { s.cleanup?.(); s.cleanup = fn(); }); }
    },
  };
  const module = {exports: {}};
  Function('require', 'module', 'exports', code)(name => {
    if (name === 'react') return react;
    if (name === './a2i-human-loops.mjs') return helpers;
    if (name === './i18n.jsx') return {useLocale: () => ({t: english => english})};
    if (name === './selectable-table.jsx') return {__esModule: true, default: 'table'};
    assert.match(name, /^@cloudscape-design\/components\/[a-z-]+$/);
    return {__esModule: true, default: name.split('/').pop()};
  }, module, module.exports);
  const expand = (node, path, seen) => {
    if (Array.isArray(node)) return node.map((item, i) => expand(item, path + '.' + i, seen));
    if (!node || typeof node !== 'object' || !('props' in node)) return node;
    if (typeof node.type === 'function') {
      const id = path + ':' + node.type.name + ':' + (node.key ?? '');
      seen.add(id);
      if (!instances.has(id)) instances.set(id, {slots: {}});
      const outer = current;
      current = instances.get(id); current.cursor = 0;
      const out = node.type(node.props);
      current = outer;
      return expand(out, id, seen);
    }
    const props = {};
    for (const [k, v] of Object.entries(node.props)) props[k] = expand(v, path + '.' + k, seen);
    return {type: node.type, props};
  };
  const render = () => {
    let tree;
    for (let pass = 0; pass < 8; pass++) {
      const seen = new Set();
      tree = expand({type: module.exports.default, props: {region: 'us-east-1', request, onPending: () => {}}}, 'root', seen);
      for (const [id, instance] of instances) if (!seen.has(id)) { for (const s of Object.values(instance.slots)) s?.cleanup?.(); instances.delete(id); }
      if (!effects.length) break;
      for (const effect of effects.splice(0)) effect();
    }
    return tree;
  };
  const settle = async () => { for (let i = 0; i < 12; i++) { await new Promise(resolve => setImmediate(resolve)); render(); } };
  const walk = (node, out) => {
    if (Array.isArray(node)) node.forEach(item => walk(item, out));
    else if (node && typeof node === 'object' && 'props' in node) { out.push(node); for (const value of Object.values(node.props)) walk(value, out); }
    return out;
  };
  const nodes = () => walk(render(), []);
  const text = node => walk(node, []).flatMap(n => n.props.children ?? []).filter(c => typeof c === 'string').join('');
  const listOf = title => nodes().find(n => n.type === 'table' && text(n.props.header).includes(title));
  const field = label => nodes().find(n => n.type === 'form-field' && n.props.label === label).props.children[0];
  await settle();
  return {
    rows: title => listOf(title)?.props.items.map(item => item.name),
    async select(title, name) { const t = listOf(title); t.props.onSelectionChange({detail: {selectedItems: t.props.items.filter(item => item.name === name)}}); await settle(); },
    async click(label) { nodes().find(n => n.type === 'button' && text(n) === label).props.onClick(); await settle(); },
    async fill(label, value) { field(label).props.onChange({detail: {value}}); await settle(); },
    detail: () => nodes().filter(n => n.type === 'div').map(text),
    alerts: () => nodes().filter(n => n.type === 'alert').map(n => n.props.type + ':' + text(n)),
    settle,
  };
}

// An Augmented AI double: flows f and g, each with loops named after it.
// Each answer waits a turn; a request whose key is held waits until released.
function service(options = {}) {
  const sent = [], held = new Map();
  const loops = {f: ['f-1', 'f-2', 'f-3', 'f-4', 'f-5'], g: ['g-1']};
  const status = new Map([['f-1', 'Completed']]);
  const page = options.page ?? 50;
  const request = async (path, init) => {
    const url = new URL(path, 'http://x');
    let key, body;
    if (init.headers['X-Amz-Target']) key = 'ListFlowDefinitions';
    else if (init.method === 'GET' && url.pathname === '/human-loops') key = 'ListHumanLoops ' + url.searchParams.get('FlowDefinitionArn').split('/').pop();
    else if (init.method === 'GET') key = 'DescribeHumanLoop ' + url.pathname.split('/').pop();
    else if (init.method === 'DELETE') key = 'DeleteHumanLoop ' + url.pathname.split('/').pop();
    else if (url.pathname === '/human-loops/stop') key = 'StopHumanLoop ' + JSON.parse(init.body).HumanLoopName;
    else key = 'StartHumanLoop ' + JSON.parse(init.body).HumanLoopName;
    sent.push({key, url, init, signal: init.signal});
    await new Promise(resolve => setImmediate(resolve));
    if (held.has(key)) await held.get(key);
    const [operation, subject] = key.split(' ');
    if (operation === 'ListFlowDefinitions') body = {FlowDefinitionSummaries: ['f', 'g'].map(name => ({FlowDefinitionArn: 'arn:flow/' + name, FlowDefinitionName: name}))};
    else if (operation === 'ListHumanLoops') {
      if (options.failList === subject) return {ok: false, status: 500, text: async () => ''};
      const all = loops[subject].filter(name => status.get(name) !== 'gone');
      const start = Number(url.searchParams.get('NextToken') ?? 0);
      body = {HumanLoopSummaries: all.slice(start, start + page).map(name => ({HumanLoopName: name, HumanLoopStatus: status.get(name) ?? 'InProgress'}))};
      if (start + page < all.length) body.NextToken = String(start + page);
    } else if (operation === 'DescribeHumanLoop') {
      if (status.get(subject) === 'gone') return {ok: false, status: 404, text: async () => '{"__type":"ResourceNotFoundException","message":"not found"}'};
      body = {HumanLoopName: subject, HumanLoopStatus: status.get(subject) ?? 'InProgress', CreationTime: '2026-12-01T00:00:00Z',
        ...(subject === 'f-1' ? {HumanLoopOutput: {OutputS3Uri: 's3://out/f-1/output.json'}} : {})};
    } else if (operation === 'StopHumanLoop') { status.set(subject, 'Stopped'); return {ok: true, status: 200, text: async () => ''}; }
    else if (operation === 'DeleteHumanLoop') { status.set(subject, 'gone'); return {ok: true, status: 204, text: async () => ''}; }
    else {
      if (options.failStart) return {ok: false, status: 409, text: async () => '{"__type":"ConflictException","message":"name in use"}'};
      loops.f.push(subject); body = {HumanLoopArn: 'arn:loop/' + subject};
    }
    return {ok: true, status: 200, text: async () => JSON.stringify(body)};
  };
  const hold = key => { let release; held.set(key, new Promise(resolve => { release = resolve; })); return () => { held.delete(key); release(); }; };
  return {request, sent, hold};
}

test('a loop list still loading for the previous flow is aborted and never shown under the flow now selected', async () => {
  const api = service();
  const ui = await panel(api.request);
  assert.deepEqual(ui.rows('Flow definitions'), ['f', 'g']);
  const release = api.hold('ListHumanLoops f');
  await ui.select('Flow definitions', 'f');
  await ui.select('Flow definitions', 'g');
  assert.deepEqual(ui.rows('Human loops'), ['g-1']);
  release();
  await ui.settle();
  assert.deepEqual(ui.rows('Human loops'), ['g-1']);
  assert.equal(api.sent.find(call => call.key === 'ListHumanLoops f').signal.aborted, true);
});

test('the detail of an earlier loop that answers last is not shown under the loop now selected', async () => {
  const api = service();
  const ui = await panel(api.request);
  await ui.select('Flow definitions', 'f');
  const release = api.hold('DescribeHumanLoop f-1');
  await ui.select('Human loops', 'f-1');
  await ui.select('Human loops', 'f-2');
  release();
  await ui.settle();
  assert.equal(api.sent.find(call => call.key === 'DescribeHumanLoop f-1').signal.aborted, true);
  assert.ok(ui.detail().includes('Status: InProgress'));
  assert.ok(ui.detail().every(line => !line.includes('Completed') && !line.includes('f-1')));
});

test('Stop and Delete send the selected loop, accept empty bodies and refresh the list', async () => {
  const api = service();
  const ui = await panel(api.request);
  await ui.select('Flow definitions', 'f');
  await ui.select('Human loops', 'f-1');
  assert.ok(ui.detail().includes('Output: s3://out/f-1/output.json'));
  await ui.select('Human loops', 'f-2');
  await ui.click('Stop');
  assert.deepEqual(ui.alerts(), ['success:Human loop stopped.']);
  assert.ok(ui.detail().includes('Status: Stopped'));
  await ui.click('Delete');
  assert.deepEqual(api.sent.filter(call => /^(Stop|Delete)HumanLoop/.test(call.key)).map(call => call.key), ['StopHumanLoop f-2', 'DeleteHumanLoop f-2']);
  assert.deepEqual(ui.rows('Human loops'), ['f-1', 'f-3', 'f-4', 'f-5']);
});

test('a stop answered after another loop is selected is not reported under it', async () => {
  const api = service();
  const ui = await panel(api.request);
  await ui.select('Flow definitions', 'f');
  await ui.select('Human loops', 'f-2');
  const release = api.hold('StopHumanLoop f-2');
  await ui.click('Stop');
  await ui.select('Human loops', 'f-3');
  release();
  await ui.settle();
  assert.deepEqual(ui.alerts(), []);
  assert.ok(ui.detail().includes('Status: InProgress'));
  await ui.click('Stop');
  assert.deepEqual(api.sent.filter(call => call.key.startsWith('StopHumanLoop')).map(call => call.key), ['StopHumanLoop f-2', 'StopHumanLoop f-3']);
});

test('Next twice walks the loop pages with the returned tokens and Previous goes back', async () => {
  const api = service({page: 2});
  const ui = await panel(api.request);
  await ui.select('Flow definitions', 'f');
  assert.deepEqual(ui.rows('Human loops'), ['f-1', 'f-2']);
  await ui.click('Next');
  assert.deepEqual(ui.rows('Human loops'), ['f-3', 'f-4']);
  await ui.click('Next');
  assert.deepEqual(ui.rows('Human loops'), ['f-5']);
  await ui.click('Previous');
  assert.deepEqual(ui.rows('Human loops'), ['f-3', 'f-4']);
  assert.deepEqual(api.sent.filter(call => call.key === 'ListHumanLoops f').map(call => call.url.searchParams.get('NextToken')), [null, '2', '4', '2']);
});

test('a failing loop list, a refused start and an invalid name keep their own errors', async () => {
  const api = service({failList: 'g', failStart: true});
  const ui = await panel(api.request);
  await ui.select('Flow definitions', 'g');
  assert.deepEqual(ui.alerts(), ['error:HTTP 500']);
  await ui.select('Flow definitions', 'f');
  assert.deepEqual(ui.alerts(), []);
  await ui.fill('Human loop name', 'Bad');
  await ui.click('Start human loop');
  assert.deepEqual(ui.alerts(), ['error:Enter 1 to 63 lowercase letters, digits and hyphens, starting and ending with a letter or digit.']);
  assert.equal(api.sent.some(call => call.key.startsWith('StartHumanLoop')), false);
  await ui.fill('Human loop name', 'f-9');
  await ui.click('Start human loop');
  assert.deepEqual(ui.alerts(), ['error:name in use']);
  assert.deepEqual(ui.rows('Human loops'), ['f-1', 'f-2', 'f-3', 'f-4', 'f-5']);
});

test('a start sends the flow, the name and the input and lists the new loop', async () => {
  const api = service();
  const ui = await panel(api.request);
  await ui.select('Flow definitions', 'f');
  await ui.fill('Human loop name', 'f-6');
  await ui.fill('Input content (JSON)', '{"x":1}');
  await ui.click('Start human loop');
  const start = api.sent.find(call => call.key === 'StartHumanLoop f-6');
  assert.deepEqual(JSON.parse(start.init.body), {HumanLoopName: 'f-6', FlowDefinitionArn: 'arn:flow/f', HumanLoopInput: {InputContent: '{"x":1}'}});
  assert.deepEqual(ui.alerts(), ['success:Started arn:loop/f-6']);
  assert.ok(ui.rows('Human loops').includes('f-6'));
});
