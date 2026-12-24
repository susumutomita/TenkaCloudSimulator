import assert from 'node:assert/strict';
import {test} from 'node:test';
import {allSteps, counted, currentToken, deadlineCall, deadlineRequest, deadlineTime, firstPager, jobActions, jobRow, listPage, nextPager, parseBody,
  previousPager, submitInput, taskRow} from '../src/deadline-jobs.mjs';

const FARM = 'farm-' + '1'.repeat(32), QUEUE = 'queue-' + '2'.repeat(32);
const ids = {farm: FARM, queue: QUEUE};
const respond = (status, text) => async () => ({ok: status < 400, status, text: async () => text});
const jobID = n => 'job-' + String(n).repeat(32).slice(0, 32);
const stepID = n => 'step-' + String(n).repeat(32).slice(0, 32);

test('requests are the rest-json requests an SDK sends, with the Region and service headers', () => {
  const list = deadlineRequest('ListJobs', 'ap-northeast-1', ids, {nextToken: 'a/b'});
  assert.equal(list.options.method, 'GET');
  assert.equal(list.options.headers['X-Simulator-Service'], 'deadline');
  assert.equal(list.options.headers['X-Simulator-Region'], 'ap-northeast-1');
  const url = new URL(list.path, 'http://x');
  assert.equal(url.pathname, '/2023-10-12/farms/' + FARM + '/queues/' + QUEUE + '/jobs');
  assert.deepEqual(Object.fromEntries(url.searchParams), {maxResults: '25', nextToken: 'a/b'});
  assert.equal(new URL(deadlineRequest('ListJobs', 'us-east-1', ids).path, 'http://x').searchParams.has('nextToken'), false);
  const update = deadlineRequest('UpdateJob', 'us-east-1', {...ids, job: jobID(3)}, {targetTaskRunStatus: 'CANCELED'});
  assert.deepEqual([update.options.method, update.options.body], ['PATCH', '{"targetTaskRunStatus":"CANCELED"}']);
  assert.equal(deadlineRequest('CreateJob', 'us-east-1', ids, {priority: 1}).options.method, 'POST');
  assert.match(deadlineRequest('ListTasks', 'us-east-1', {...ids, job: jobID(3), step: stepID(4)}).path, /\/steps\/step-4{32}\/tasks\?/);
  assert.throws(() => deadlineRequest('GetJob', 'us-east-1', {...ids, job: '../x'}), /Invalid job/);
  assert.throws(() => deadlineRequest('ListTasks', 'us-east-1', {...ids, job: jobID(3), step: 'x'}), /Invalid step/);
  assert.throws(() => deadlineRequest('ListJobs', 'us-east-1', {farm: 'x', queue: QUEUE}), /Invalid farm/);
  assert.throws(() => deadlineRequest('DeleteJob', 'us-east-1', ids));
});

test('an empty or 204 body is an empty object and a failure carries the service code', async () => {
  assert.deepEqual(parseBody(''), {});
  assert.throws(() => parseBody('[1]'));
  assert.deepEqual(await deadlineCall(respond(204, ''), 'us-east-1', 'UpdateJob', {...ids, job: jobID(1)}, {priority: 1}), {});
  assert.deepEqual(await deadlineCall(respond(200, ''), 'us-east-1', 'UpdateJob', {...ids, job: jobID(1)}, {priority: 1}), {});
  await assert.rejects(deadlineCall(respond(409, '{"__type":"ConflictException","message":"archived"}'), 'us-east-1', 'UpdateJob', {...ids, job: jobID(1)}, {}),
    error => error.message === 'archived' && error.code === 'ConflictException');
  await assert.rejects(deadlineCall(respond(500, ''), 'us-east-1', 'GetJob', {...ids, job: jobID(1)}), /HTTP 500/);
});

test('rows, counts, times and the submit form', () => {
  assert.equal(deadlineTime('2026-12-01T09:30:15.250Z'), '2026-12-01T09:30:15.250Z');
  assert.equal(deadlineTime(Date.UTC(2026, 11, 1) / 1000), '2026-12-01T00:00:00.000Z');
  assert.equal(deadlineTime('soon'), '');
  assert.deepEqual(jobRow({jobId: 'j', name: 'n', lifecycleStatus: 'CREATE_COMPLETE', taskRunStatus: 'READY', priority: 5}).status, 'READY');
  assert.equal(counted({READY: 2, PENDING: 0, SUCCEEDED: 1}), 'READY 2, SUCCEEDED 1');
  assert.equal(taskRow({taskId: 't', runStatus: 'READY', parameters: {Frame: {int: '3'}, Pass: {string: 'a'}}}).parameters, 'Frame=3, Pass=a');
  assert.throws(() => listPage({}, 'jobs'), /Invalid jobs list/);
  assert.deepEqual(submitInput('name: x', 'YAML', ' 100 '), {input: {template: 'name: x', templateType: 'YAML', priority: 100}});
  for (const [template, type, priority, error] of [['', 'YAML', '1', 'template'], ['x', 'XML', '1', 'type'], ['x', 'JSON', '101', 'priority'], ['x', 'JSON', '-1', 'priority'], ['x', 'JSON', '1.5', 'priority']])
    assert.deepEqual(submitInput(template, type, priority), {error});
  assert.deepEqual(jobActions.map(a => a.key), ['READY', 'SUSPENDED', 'CANCELED', 'SUCCEEDED', 'FAILED', 'ARCHIVED']);
  assert.deepEqual(jobActions.at(-1).input, {lifecycleStatus: 'ARCHIVED'});
});

test('steps follow nextToken from a tokenless request and stop at their bound', async () => {
  const sent = [];
  const pages = {'': {steps: [{stepId: stepID(1), name: 'A'}], nextToken: 't1'}, t1: {steps: [{stepId: stepID(2), name: 'B'}]}};
  const request = async path => { const token = new URL(path, 'http://x').searchParams.get('nextToken'); sent.push(token); return {ok: true, status: 200, text: async () => JSON.stringify(pages[token ?? ''])}; };
  const result = await allSteps(request, 'us-east-1', {...ids, job: jobID(1)});
  assert.deepEqual(sent, [null, 't1']);
  assert.deepEqual(result.steps.map(s => s.name), ['A', 'B']);
  assert.equal(result.truncated, false);
  const endless = async () => ({ok: true, status: 200, text: async () => '{"steps":[],"nextToken":"again"}'});
  assert.equal((await allSteps(endless, 'us-east-1', {...ids, job: jobID(1)}, undefined, 3)).truncated, true);
});

test('the pager starts tokenless, stores each token at the next index and goes back', () => {
  let pager = firstPager();
  assert.equal(currentToken(pager), undefined);
  pager = nextPager(nextPager(pager, 'n1'), 'n2');
  assert.deepEqual([pager.index, pager.tokens], [2, [undefined, 'n1', 'n2']]);
  assert.equal(nextPager(pager, undefined), pager);
  assert.equal(currentToken(previousPager(pager)), 'n1');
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
  const code = transformSync(readFileSync(new URL('../src/deadline-jobs.jsx', import.meta.url), 'utf8'), {loader: 'jsx', format: 'cjs', target: 'es2022'}).code;
  const helpers = await import('../src/deadline-jobs.mjs');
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
    if (name === './deadline-jobs.mjs') return helpers;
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
      tree = expand({type: module.exports.default, props: {region: 'us-east-1', request, farm: FARM, queue: QUEUE, onPending: () => {}}}, 'root', seen);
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
    rows: (title, key = 'name') => listOf(title)?.props.items.map(item => item[key]),
    async select(title, name) { const t = listOf(title); t.props.onSelectionChange({detail: {selectedItems: t.props.items.filter(item => item.name === name || item.id === name)}}); await settle(); },
    async click(label, index = 0) { nodes().filter(n => n.type === 'button' && text(n) === label)[index].props.onClick(); await settle(); },
    async fill(label, value) { field(label).props.onChange({detail: {value}}); await settle(); },
    detail: () => nodes().filter(n => n.type === 'div').map(text),
    async choose(label, value) { field(label).props.onChange({detail: {selectedOption: {value, label: value}}}); await settle(); },
    alerts: () => nodes().filter(n => n.type === 'alert').map(n => n.props.type + ':' + text(n)),
    settle,
  };
}

// A Deadline Cloud double: jobs a and b, each with two steps named after the
// job and tasks per step. Each answer waits a turn; a request whose key is
// held waits until released.
function service(options = {}) {
  const sent = [], held = new Map();
  const jobs = [];
  const add = (n, name) => jobs.push({jobId: jobID(n), name, lifecycleStatus: 'CREATE_COMPLETE', taskRunStatus: 'READY', priority: 50,
    taskRunStatusCounts: {READY: 2}, steps: [{stepId: stepID(n), name: name + '-render', tasks: options.tasks ?? 2}]});
  add(1, 'a'); add(2, 'b');
  for (const [n, name] of options.more ?? []) add(n, name);
  const page = options.page ?? 25;
  const request = async (path, init) => {
    const url = new URL(path, 'http://x');
    const parts = url.pathname.split('/');
    const job = parts[7], step = parts[9];
    let key;
    if (init.method === 'POST') key = 'CreateJob';
    else if (init.method === 'PATCH') key = 'UpdateJob ' + job;
    else if (parts.length === 7) key = 'ListJobs';
    else if (parts.length === 8) key = 'GetJob ' + job;
    else if (parts.length === 9) key = 'ListSteps ' + job;
    else key = 'ListTasks ' + step;
    sent.push({key, url, init, signal: init.signal});
    await new Promise(resolve => setImmediate(resolve));
    if (held.has(key)) await held.get(key);
    const found = jobs.find(j => j.jobId === job);
    const start = Number(url.searchParams.get('nextToken') ?? 0);
    let body;
    if (key === 'ListJobs') {
      if (options.failList) return {ok: false, status: 500, text: async () => ''};
      body = {jobs: jobs.slice(start, start + page).map(({steps, ...j}) => j)};
      if (start + page < jobs.length) body.nextToken = String(start + page);
    } else if (key === 'CreateJob') {
      const input = JSON.parse(init.body);
      if (options.failCreate) return {ok: false, status: 400, text: async () => '{"__type":"ValidationException","message":"bad template"}'};
      add(jobs.length + 3, 'new-' + input.priority);
      body = {jobId: jobs.at(-1).jobId};
    } else if (key.startsWith('UpdateJob')) {
      const input = JSON.parse(init.body);
      if (found.lifecycleStatus === 'ARCHIVED') return {ok: false, status: 409, text: async () => '{"__type":"ConflictException","message":"archived"}'};
      if (input.lifecycleStatus) found.lifecycleStatus = input.lifecycleStatus;
      if (input.targetTaskRunStatus) found.taskRunStatus = input.targetTaskRunStatus;
      return {ok: true, status: 200, text: async () => ''};
    } else if (key.startsWith('GetJob')) {
      const {steps, ...j} = found; body = j;
    } else if (key.startsWith('ListSteps')) {
      body = {steps: found.steps.map(s => ({stepId: s.stepId, name: s.name, taskRunStatus: found.taskRunStatus, taskRunStatusCounts: {READY: s.tasks}}))};
    } else {
      const owner = jobs.find(j => j.steps.some(s => s.stepId === step));
      const total = owner.steps.find(s => s.stepId === step).tasks;
      const items = [];
      for (let i = start; i < Math.min(total, start + page); i++) items.push({taskId: 'task-' + step.slice(5) + '-' + i, runStatus: owner.taskRunStatus, parameters: {Frame: {int: String(i + 1)}}});
      body = {tasks: items};
      if (start + page < total) body.nextToken = String(start + page);
    }
    return {ok: true, status: 200, text: async () => JSON.stringify(body)};
  };
  const hold = key => { let release; held.set(key, new Promise(resolve => { release = resolve; })); return () => { held.delete(key); release(); }; };
  return {request, sent, hold, jobs};
}

test('a job detail still loading for the previous job is aborted and never shown under the job now selected', async () => {
  const api = service();
  const ui = await panel(api.request);
  assert.deepEqual(ui.rows('Jobs'), ['a', 'b']);
  const release = api.hold('GetJob ' + jobID(1));
  const releaseSteps = api.hold('ListSteps ' + jobID(1));
  await ui.select('Jobs', jobID(1));
  await ui.select('Jobs', jobID(2));
  release(); releaseSteps();
  await ui.settle();
  assert.ok(ui.detail().includes('Name: b'));
  assert.ok(ui.detail().every(line => line !== 'Name: a'));
  assert.deepEqual(ui.rows('Steps'), ['b-render']);
  assert.equal(api.sent.find(call => call.key === 'GetJob ' + jobID(1)).signal.aborted, true);
});

test('tasks of the previous step that answer last are not shown under the step now selected', async () => {
  const api = service({more: [[3, 'c']]});
  api.jobs[0].steps.push({stepId: stepID(5), name: 'a-encode', tasks: 1});
  const ui = await panel(api.request);
  await ui.select('Jobs', jobID(1));
  const release = api.hold('ListTasks ' + stepID(1));
  await ui.select('Steps', stepID(1));
  await ui.select('Steps', stepID(5));
  release();
  await ui.settle();
  assert.deepEqual(ui.rows('Tasks', 'id'), ['task-' + '5'.repeat(32) + '-0']);
  assert.equal(api.sent.find(call => call.key === 'ListTasks ' + stepID(1)).signal.aborted, true);
});

test('an update answered after another job is selected is not reported under it, and an action names the selected job', async () => {
  const api = service();
  const ui = await panel(api.request);
  await ui.select('Jobs', jobID(1));
  const release = api.hold('UpdateJob ' + jobID(1));
  await ui.click('Cancel');
  await ui.select('Jobs', jobID(2));
  release();
  await ui.settle();
  assert.deepEqual(ui.alerts(), []);
  await ui.click('Suspend');
  const updates = api.sent.filter(call => call.key.startsWith('UpdateJob'));
  assert.deepEqual(updates.map(call => [call.key, JSON.parse(call.init.body)]), [['UpdateJob ' + jobID(1), {targetTaskRunStatus: 'CANCELED'}], ['UpdateJob ' + jobID(2), {targetTaskRunStatus: 'SUSPENDED'}]]);
  assert.deepEqual(ui.alerts(), ['success:Job updated: SUSPENDED']);
  assert.ok(ui.detail().includes('Run status: SUSPENDED'));
});

test('an empty 200 update body refreshes the job, and a refused update keeps its own error', async () => {
  const api = service();
  const ui = await panel(api.request);
  await ui.select('Jobs', jobID(1));
  await ui.click('Archive');
  assert.ok(ui.detail().includes('Lifecycle: ARCHIVED'));
  api.jobs[0].lifecycleStatus = 'CREATE_COMPLETE';
  await ui.click('Archive');
  api.jobs[0].lifecycleStatus = 'ARCHIVED';
  await ui.click('Cancel');
  assert.deepEqual(ui.alerts(), ['error:archived']);
});

test('Next twice walks the job pages with the returned tokens and Previous goes back', async () => {
  const api = service({more: [[3, 'c'], [4, 'd'], [5, 'e']], page: 2});
  const ui = await panel(api.request);
  assert.deepEqual(ui.rows('Jobs'), ['a', 'b']);
  await ui.click('Next');
  assert.deepEqual(ui.rows('Jobs'), ['c', 'd']);
  await ui.click('Next');
  assert.deepEqual(ui.rows('Jobs'), ['e']);
  await ui.click('Previous');
  assert.deepEqual(ui.rows('Jobs'), ['c', 'd']);
  assert.deepEqual(api.sent.filter(call => call.key === 'ListJobs').map(call => call.url.searchParams.get('nextToken')), [null, '2', '4', '2']);
});

test('task pages follow their own tokens', async () => {
  const api = service({tasks: 3, page: 2});
  const ui = await panel(api.request);
  await ui.select('Jobs', jobID(1));
  await ui.select('Steps', stepID(1));
  assert.deepEqual(ui.rows('Tasks', 'parameters'), ['Frame=1', 'Frame=2']);
  await ui.click('Next', 1);
  assert.deepEqual(ui.rows('Tasks', 'parameters'), ['Frame=3']);
});

test('a failing job list, an invalid form and a refused submit keep their own errors', async () => {
  const failing = service({failList: true});
  let ui = await panel(failing.request);
  assert.deepEqual(ui.alerts(), ['error:HTTP 500']);
  const api = service({failCreate: true});
  ui = await panel(api.request);
  await ui.click('Submit job');
  assert.deepEqual(ui.alerts(), ['error:Paste an Open Job Description job template.']);
  assert.equal(api.sent.some(call => call.key === 'CreateJob'), false);
  await ui.fill('Job template', 'name: x');
  await ui.fill('Priority', '101');
  await ui.click('Submit job');
  assert.deepEqual(ui.alerts(), ['error:Priority must be a whole number from 0 to 100.']);
  await ui.fill('Priority', '7');
  await ui.click('Submit job');
  assert.deepEqual(ui.alerts(), ['error:bad template']);
});

test('a submit sends the template, its type and priority and lists the new job', async () => {
  const api = service();
  const ui = await panel(api.request);
  await ui.fill('Job template', '{"name":"x"}');
  await ui.choose('Template type', 'JSON');
  await ui.fill('Priority', '9');
  await ui.click('Submit job');
  const create = api.sent.find(call => call.key === 'CreateJob');
  assert.deepEqual(JSON.parse(create.init.body), {template: '{"name":"x"}', templateType: 'JSON', priority: 9});
  assert.deepEqual(ui.alerts(), ['success:Submitted ' + api.jobs.at(-1).jobId]);
  assert.ok(ui.rows('Jobs').includes('new-9'));
});
