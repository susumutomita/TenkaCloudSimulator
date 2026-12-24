import test from 'node:test';
import assert from 'node:assert/strict';
import {collectPages, domainRows, executionRows, formatTime, parseBody, startInput, startProblem, targetFor, validName, validRetention} from '../src/swf-workflows.mjs';

test('the signed JSON target names the SimpleWorkflowService operation', () => {
  assert.equal(targetFor('ListDomains'), 'SimpleWorkflowService.ListDomains');
});

test('an empty or 204 body is an empty object and other bodies are parsed', () => {
  assert.deepEqual([parseBody(''), parseBody('  \n'), parseBody(undefined), parseBody('{"runId":"r"}')], [{}, {}, {}, {runId: 'r'}]);
  assert.throws(() => parseBody('{'));
});

test('names follow the documented SWF rule', () => {
  for (const good of ['order', 'a b', 'ü', 'x'.repeat(256)]) assert.equal(validName(good), true, good);
  for (const bad of ['', 'arn', 'a:b', 'a/b', 'a|b', 'a\u0001b', 'a\u007fb', 'x'.repeat(257)]) assert.equal(validName(bad), false, bad);
});

test('retention is NONE or at most 90 whole days', () => {
  for (const good of ['NONE', '0', '7', ' 90 ']) assert.equal(validRetention(good), true, good);
  for (const bad of ['', '91', '-1', '1.5', 'none', '123456789']) assert.equal(validRetention(bad), false, bad);
});

test('paging keeps the first request tokenless, sends each returned token next and reports a long list as truncated', async () => {
  const seen = [];
  const pages = {undefined: {items: [1, 2], nextPageToken: 'a'}, a: {items: [3], nextPageToken: 'b'}, b: {items: [4]}};
  const done = await collectPages(async token => { seen.push(token); return pages[token]; }, page => page.items);
  assert.deepEqual(seen, [undefined, 'a', 'b']);
  assert.deepEqual(done, {items: [1, 2, 3, 4], truncated: false});
  let calls = 0;
  const endless = await collectPages(async () => { calls++; return {items: [calls], nextPageToken: 't' + calls}; }, page => page.items);
  assert.equal(endless.truncated, true);
  assert.equal(endless.items.length, 50);
});

test('domains are listed by name with status, description and ARN', () => {
  const rows = domainRows([{name: 'b', status: 'DEPRECATED', arn: 'arn:b'}, {name: 'a', status: 'REGISTERED', description: 'd'}]);
  assert.deepEqual(rows.map(r => [r.name, r.status, r.description, r.arn]), [['a', 'REGISTERED', 'd', ''], ['b', 'DEPRECATED', '', 'arn:b']]);
});

test('open executions precede closed ones and each group is newest first', () => {
  const info = (id, run, start, status, close) => ({execution: {workflowId: id, runId: run}, workflowType: {name: 'wf', version: '1'},
    executionStatus: status, closeStatus: close, startTimestamp: start, closeTimestamp: close ? start + 5 : undefined});
  const rows = executionRows([info('o1', 'r', 10, 'OPEN'), info('o2', 'r', 20, 'OPEN')], [info('c1', 'r', 30, 'CLOSED', 'COMPLETED'), info('c2', 'r', 40, 'CLOSED', 'FAILED')]);
  assert.deepEqual(rows.map(r => r.workflowId), ['o2', 'o1', 'c2', 'c1']);
  assert.deepEqual([rows[0].closeStatus, rows[2].closeStatus, rows[2].closed], ['', 'FAILED', 45]);
});

test('a start request trims identifiers, omits empty input and names the first invalid field', () => {
  const form = {workflowId: ' w1 ', typeName: ' wf ', typeVersion: '1', input: ''};
  assert.deepEqual(startInput('d', form), {domain: 'd', workflowId: 'w1', workflowType: {name: 'wf', version: '1'}});
  assert.equal(startInput('d', {...form, input: '{"a":1}'}).input, '{"a":1}');
  assert.equal(startProblem(form), '');
  assert.deepEqual([startProblem({...form, workflowId: 'a/b'}), startProblem({...form, typeName: ''}), startProblem({...form, typeVersion: 'arn'})], ['workflowId', 'typeName', 'typeVersion']);
});

test('timestamps are epoch seconds rendered in UTC and an absent time is blank', () => {
  assert.equal(formatTime(Date.UTC(2026, 10, 6, 12) / 1000), '2026-11-06T12:00:00.000Z');
  assert.equal(formatTime(0), '');
});

// The panel is compiled from its JSX and driven through a small hook runtime
// that reruns an effect when its dependencies change, so selections and clicks
// run the panel's own handlers and effects. It is not a browser test.
async function panel(request) {
  const {readFileSync} = await import('node:fs');
  const {createRequire} = await import('node:module');
  const {transformSync} = createRequire(import.meta.url)('esbuild');
  const code = transformSync(readFileSync(new URL('../src/swf-workflows.jsx', import.meta.url), 'utf8'), {loader: 'jsx', format: 'cjs', target: 'es2022'}).code;
  const helpers = await import('../src/swf-workflows.mjs');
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
    if (name === './swf-workflows.mjs') return helpers;
    if (name === './i18n.jsx') return {useLocale: () => ({t: english => english})};
    if (name === './selectable-table.jsx') return {__esModule: true, default: 'table'};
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
  const table = key => nodes().find(n => n.type === 'table' && n.props.trackBy === key);
  await settle();
  return {
    async domain(name) { table('name').props.onSelectionChange({detail: {selectedItems: [{name}]}}); await settle(); },
    executions: () => table('key').props.items.map(e => e.workflowId),
    async history() {
      const executions = table('key');
      executions.props.onSelectionChange({detail: {selectedItems: [executions.props.items[0]]}});
      nodes().find(n => n.type === 'button' && n.props.children.join('') === 'Show history').props.onClick();
      await settle();
    },
    async terminate() {
      const executions = table('key');
      executions.props.onSelectionChange({detail: {selectedItems: [executions.props.items[0]]}});
      nodes().find(n => n.type === 'button' && n.props.children.join('') === 'Terminate').props.onClick();
      await settle();
    },
    async deselect() { table('key').props.onSelectionChange({detail: {selectedItems: []}}); await settle(); },
    events: () => (table('eventId')?.props.items || []).map(e => e.eventType),
    alerts: () => nodes().filter(n => n.type === 'alert').map(n => n.props.children.join('')),
    settle,
  };
}

// A Simple Workflow Service double with domains a and b, one open execution
// in each. Each answer waits a turn; an operation on a domain in held waits
// until it is released. History is known only in the execution's own domain.
function workflows() {
  const sent = [], held = new Map();
  const info = domain => ({execution: {workflowId: 'wf-' + domain, runId: 'run-' + domain}, workflowType: {name: 'order', version: '1'}, executionStatus: 'OPEN', startTimestamp: 100});
  const request = async (path, init) => {
    const operation = init.headers['X-Amz-Target'].split('.')[1];
    const input = JSON.parse(init.body);
    const key = operation + ' ' + (input.domain || '');
    sent.push({key, input});
    await new Promise(resolve => setImmediate(resolve));
    if (held.has(key)) await held.get(key).promise;
    let body;
    if (operation === 'ListDomains') body = {domainInfos: input.registrationStatus === 'REGISTERED' ? [{name: 'a', status: 'REGISTERED'}, {name: 'b', status: 'REGISTERED'}] : []};
    else if (operation === 'ListOpenWorkflowExecutions') body = {executionInfos: [info(input.domain)]};
    else if (operation === 'ListClosedWorkflowExecutions') body = {executionInfos: []};
    else if (operation === 'TerminateWorkflowExecution' && input.workflowId === 'wf-' + input.domain) body = {};
    else if (operation === 'GetWorkflowExecutionHistory' && input.execution.workflowId === 'wf-' + input.domain)
      body = {events: [{eventId: 1, eventType: 'WorkflowExecutionStarted', eventTimestamp: 100}]};
    else return {ok: false, status: 400, text: async () => JSON.stringify({__type: 'com.amazonaws.swf.base.model#UnknownResourceFault', message: 'Unknown execution: ' + key})};
    return {ok: true, status: 200, text: async () => JSON.stringify(body)};
  };
  const hold = key => { let release; held.set(key, {promise: new Promise(resolve => { release = resolve; })}); return () => { held.delete(key); release(); }; };
  return {request, sent, hold};
}

test('executions still loading for the previous domain never replace those of the domain now selected', async () => {
  const api = workflows();
  const release = api.hold('ListOpenWorkflowExecutions a');
  const ui = await panel(api.request);
  await ui.domain('b');
  assert.deepEqual(ui.executions(), ['wf-b']);
  release();
  await ui.settle();
  assert.deepEqual(ui.executions(), ['wf-b']);
  // The history request names the selected domain and its own execution.
  await ui.history();
  const history = api.sent.find(call => call.key.startsWith('GetWorkflowExecutionHistory'));
  assert.deepEqual([history.input.domain, history.input.execution.workflowId], ['b', 'wf-b']);
  assert.deepEqual(ui.alerts(), ['History loaded']);
});

test('a Terminate answered after another domain is selected does not list the previous domain again', async () => {
  const api = workflows();
  const ui = await panel(api.request);
  assert.deepEqual(ui.executions(), ['wf-a']);
  const release = api.hold('TerminateWorkflowExecution a');
  await ui.terminate();
  await ui.domain('b');
  assert.deepEqual(ui.executions(), ['wf-b']);
  const listed = () => api.sent.filter(call => call.key === 'ListOpenWorkflowExecutions a').length;
  const before = listed();
  release();
  await ui.settle();
  assert.deepEqual(ui.executions(), ['wf-b']);
  assert.equal(listed(), before);
  await ui.history();
  const history = api.sent.find(call => call.key.startsWith('GetWorkflowExecutionHistory'));
  assert.deepEqual([history.input.domain, history.input.execution.workflowId], ['b', 'wf-b']);
  assert.deepEqual(ui.events(), ['WorkflowExecutionStarted']);
});

test('a history answered after another domain is selected is not shown under it', async () => {
  const api = workflows();
  const ui = await panel(api.request);
  const release = api.hold('GetWorkflowExecutionHistory a');
  await ui.history();
  await ui.domain('b');
  release();
  await ui.settle();
  assert.deepEqual(ui.executions(), ['wf-b']);
  assert.deepEqual(ui.events(), []);
});

test('a history answered after its execution is no longer selected is not shown', async () => {
  const api = workflows();
  const ui = await panel(api.request);
  const release = api.hold('GetWorkflowExecutionHistory a');
  await ui.history();
  await ui.deselect();
  release();
  await ui.settle();
  assert.deepEqual(ui.events(), []);
});
