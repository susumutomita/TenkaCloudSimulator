import assert from 'node:assert/strict';
import {test} from 'node:test';
import {currentToken, dmsCall, dmsPage, dmsRequest, dmsTime, endpointRow, firstPager, latestOnly, nextPager, parseBody, previousPager,
  replicationRow, startInput, startTypes, tableRow, taskRow} from '../src/dms-replication.mjs';

const respond = (status, text) => async () => ({ok: status < 400, status, text: async () => text});

test('an operation is sent as the signed JSON 1.1 target with its Region', () => {
  const {path, options} = dmsRequest('DescribeEndpoints', 'ap-northeast-1', {MaxRecords: 20});
  assert.equal(path, '/');
  assert.equal(options.headers['X-Amz-Target'], 'AmazonDMSv20160101.DescribeEndpoints');
  assert.equal(options.headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.equal(options.body, '{"MaxRecords":20}');
  assert.throws(() => dmsRequest('DeleteEndpoint', 'us-east-1', {}));
});

test('an empty or 204 body is an empty object and a failure carries the code', async () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody(' \n'), {});
  assert.throws(() => parseBody('[1]'));
  assert.deepEqual(await dmsCall(respond(204, ''), 'us-east-1', 'StartReplication', {}), {});
  await assert.rejects(dmsCall(respond(400, '{"__type":"InvalidResourceStateFault","message":"not running"}'), 'us-east-1', 'StartReplication', {}),
    error => error.message === 'not running' && error.code === 'InvalidResourceStateFault');
  await assert.rejects(dmsCall(respond(500, ''), 'us-east-1', 'StartReplication', {}), /HTTP 500/);
});

test('a list that matches nothing is an empty first page, but a missing resource stays an error', async () => {
  const notFound = respond(400, '{"__type":"ResourceNotFoundFault","message":"No Endpoints found matching provided filters."}');
  assert.deepEqual(await dmsPage(notFound, 'us-east-1', 'DescribeEndpoints', 'Endpoints'), {items: [], marker: undefined});
  await assert.rejects(dmsPage(notFound, 'us-east-1', 'DescribeEndpoints', 'Endpoints', 'm1'), /No Endpoints/);
  await assert.rejects(dmsPage(notFound, 'us-east-1', 'DescribeTableStatistics', 'TableStatistics', undefined, undefined, {ReplicationTaskArn: 'arn'}), /No Endpoints/);
  await assert.rejects(dmsPage(respond(200, '{}'), 'us-east-1', 'DescribeEndpoints', 'Endpoints'), /Invalid DMS list response/);
});

test('Next twice and Previous follow the stored markers from a tokenless first page', async () => {
  const sent = [];
  const pages = {'': {Endpoints: [{EndpointArn: 'a'}], Marker: 'm1'}, m1: {Endpoints: [{EndpointArn: 'b'}], Marker: 'm2'}, m2: {Endpoints: [{EndpointArn: 'c'}]}};
  const request = async (_, options) => {
    const input = JSON.parse(options.body);
    sent.push(input.Marker);
    return {ok: true, status: 200, text: async () => JSON.stringify(pages[input.Marker ?? ''])};
  };
  let pager = firstPager();
  let page = await dmsPage(request, 'us-east-1', 'DescribeEndpoints', 'Endpoints', currentToken(pager));
  pager = nextPager(pager, page.marker);
  page = await dmsPage(request, 'us-east-1', 'DescribeEndpoints', 'Endpoints', currentToken(pager));
  pager = nextPager(pager, page.marker);
  page = await dmsPage(request, 'us-east-1', 'DescribeEndpoints', 'Endpoints', currentToken(pager));
  assert.deepEqual(page, {items: [{EndpointArn: 'c'}], marker: undefined});
  assert.equal(nextPager(pager, page.marker), pager);
  pager = previousPager(pager);
  await dmsPage(request, 'us-east-1', 'DescribeEndpoints', 'Endpoints', currentToken(pager));
  assert.deepEqual(sent, [undefined, 'm1', 'm2', 'm1']);
  assert.deepEqual(previousPager(firstPager()), firstPager());
});

test('a response for an earlier selection that resolves last is dropped', async () => {
  const latest = latestOnly();
  const applied = [];
  let releaseFirst;
  const first = new Promise(resolve => { releaseFirst = resolve; });
  const isFirstCurrent = latest.begin();
  const load = first.then(value => { if (isFirstCurrent()) applied.push(value); });
  const isSecondCurrent = latest.begin();
  if (isSecondCurrent()) applied.push('task-b');
  releaseFirst('task-a');
  await load;
  assert.deepEqual(applied, ['task-b']);
});

test('rows map wire timestamps in epoch seconds and keep the status', () => {
  const at = Date.UTC(2026, 11, 1, 12, 0, 0, 123) / 1000;
  assert.equal(dmsTime(at), '2026-12-01T12:00:00.123Z');
  assert.equal(dmsTime('2026-12-01'), '');
  const task = taskRow({ReplicationTaskArn: 'arn:t', ReplicationTaskIdentifier: 'load', Status: 'stopped', ReplicationTaskStartDate: at,
    StopReason: 'Stop Reason FULL_LOAD_ONLY_FINISHED', ReplicationTaskStats: {FullLoadProgressPercent: 50, TablesLoaded: 1, TablesErrored: 1}});
  assert.deepEqual([task.status, task.progress, task.loaded, task.errored, task.ran, task.started], ['stopped', '50%', 1, 1, true, '2026-12-01T12:00:00.123Z']);
  assert.equal(taskRow({ReplicationTaskArn: 'arn:t', Status: 'ready'}).ran, false);
  const replication = replicationRow({ReplicationConfigArn: 'arn:c', Status: 'failed', FailureMessages: ['a', 'b']});
  assert.deepEqual([replication.failure, replication.ran], ['a b', true]);
  assert.equal(replicationRow({ReplicationConfigArn: 'arn:c', Status: 'created'}).ran, false);
  assert.equal(endpointRow({EndpointArn: 'e', S3Settings: {BucketName: 'b', BucketFolder: '/out/'}}).location, 's3://b/out/');
  assert.equal(endpointRow({EndpointArn: 'e', S3Settings: {BucketName: 'b'}}).location, 's3://b/');
  const table = tableRow({SchemaName: 'hr', TableName: 'dept', TableState: 'Table error', FullLoadRows: 0, FullLoadStartTime: at});
  assert.deepEqual([table.id, table.state, table.rows, table.started, table.ended], ['hr.dept', 'Table error', 0, '2026-12-01T12:00:00.123Z', '']);
});

test('start types follow the first-run rule of each kind', () => {
  assert.deepEqual(startTypes('task', false), ['start-replication']);
  assert.deepEqual(startTypes('task', true), ['resume-processing', 'reload-target']);
  assert.deepEqual(startTypes('replication', true), ['reload-target']);
  assert.deepEqual(startInput('task', 'arn:t', 'resume-processing'), {ReplicationTaskArn: 'arn:t', StartReplicationTaskType: 'resume-processing'});
  assert.deepEqual(startInput('replication', 'arn:c', 'start-replication'), {ReplicationConfigArn: 'arn:c', StartReplicationType: 'start-replication'});
  assert.throws(() => startInput('replication', 'arn:c', 'resume-processing'));
  assert.throws(() => startInput('task', '', 'reload-target'));
});

// The panel is compiled from its JSX and rendered by a small keyed runtime:
// function components keep their hooks per position and key, an element whose
// key changes is a new instance (its effects are cleaned up), and effects rerun
// when their dependencies change. It is not a browser test.
async function panel(request) {
  const {readFileSync} = await import('node:fs');
  const {createRequire} = await import('node:module');
  const {transformSync} = createRequire(import.meta.url)('esbuild');
  const code = transformSync(readFileSync(new URL('../src/dms-replication.jsx', import.meta.url), 'utf8'), {loader: 'jsx', format: 'cjs', target: 'es2022'}).code;
  const helpers = await import('../src/dms-replication.mjs');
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
    if (name === './dms-replication.mjs') return helpers;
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
  const tables = () => nodes().filter(n => n.type === 'table');
  const text = node => walk(node, []).flatMap(n => n.props.children ?? []).filter(c => typeof c === 'string').join('');
  const listOf = title => tables().find(t => text(t.props.header).includes(title));
  await settle();
  return {
    rows: title => listOf(title).props.items.map(item => item.name),
    async select(title, name) { const t = listOf(title); t.props.onSelectionChange({detail: {selectedItems: t.props.items.filter(item => item.name === name)}}); await settle(); },
    statistics: () => (tables().find(t => t.props.trackBy === 'id' && text(t.props.header).includes('Table statistics'))?.props.items ?? []).map(r => r.table),
    async click(label, index = 0) { nodes().filter(n => n.type === 'button' && text(n) === label)[index].props.onClick(); await settle(); },
    alerts: () => nodes().filter(n => n.type === 'alert').map(n => n.props.type + ':' + text(n)),
    settle,
  };
}

// A DMS double: two tasks a and b, one table each named after its task. Each
// answer waits a turn; an operation on a held task waits until released.
function migrations(options = {}) {
  const sent = [], held = new Map();
  const task = (name, ran) => ({ReplicationTaskArn: 'arn:task:' + name, ReplicationTaskIdentifier: name, Status: ran ? 'stopped' : 'ready', MigrationType: 'full-load',
    ...(ran ? {ReplicationTaskStats: {FullLoadProgressPercent: 100, TablesLoaded: 1, TablesErrored: 0}} : {})});
  const ran = new Set();
  const request = async (path, init) => {
    const operation = init.headers['X-Amz-Target'].split('.')[1];
    const input = JSON.parse(init.body);
    const arn = input.ReplicationTaskArn ?? input.ReplicationConfigArn ?? '';
    const key = operation + ' ' + arn;
    sent.push({key, input, signal: init.signal});
    await new Promise(resolve => setImmediate(resolve));
    if (held.has(key)) await held.get(key).promise;
    const name = arn.split(':').pop();
    let body;
    if (operation === 'DescribeReplicationTasks') {
      const all = [task('a', ran.has('a')), task('b', ran.has('b')), ...(options.more ?? [])];
      const start = input.Marker ? Number(input.Marker) : 0;
      body = {ReplicationTasks: all.slice(start, start + (options.page ?? 50))};
      if (start + (options.page ?? 50) < all.length) body.Marker = String(start + (options.page ?? 50));
    } else if (operation === 'DescribeTableStatistics') body = {ReplicationTaskArn: arn, TableStatistics: ran.has(name) ? [{SchemaName: 's', TableName: name, TableState: 'Table completed', FullLoadRows: 1}] : []};
    else if (operation === 'StartReplicationTask') { ran.add(name); body = {ReplicationTask: task(name, true)}; }
    else if (operation === 'DescribeReplications') return {ok: false, status: 400, text: async () => JSON.stringify({__type: 'ResourceNotFoundFault', message: 'No replications found matching provided filters.'})};
    else if (options.failInstances && operation === 'DescribeReplicationInstances') return {ok: false, status: 500, text: async () => ''};
    else body = {[{DescribeReplicationInstances: 'ReplicationInstances', DescribeEndpoints: 'Endpoints'}[operation]]: []};
    return {ok: true, status: 200, text: async () => JSON.stringify(body)};
  };
  const hold = key => { let release; held.set(key, {promise: new Promise(resolve => { release = resolve; })}); return () => { held.delete(key); release(); }; };
  return {request, sent, hold, ran};
}

test('statistics still loading for the previous task are aborted and never shown under the task now selected', async () => {
  const api = migrations();
  api.ran.add('a'); api.ran.add('b');
  const ui = await panel(api.request);
  assert.deepEqual(ui.rows('Replication tasks'), ['a', 'b']);
  const release = api.hold('DescribeTableStatistics arn:task:a');
  await ui.select('Replication tasks', 'a');
  await ui.select('Replication tasks', 'b');
  assert.deepEqual(ui.statistics(), ['b']);
  release();
  await ui.settle();
  assert.deepEqual(ui.statistics(), ['b']);
  assert.equal(api.sent.find(call => call.key === 'DescribeTableStatistics arn:task:a').signal.aborted, true);
});

test('a start answered after another task is selected is not reported under it, and Start names the selected task', async () => {
  const api = migrations();
  const ui = await panel(api.request);
  await ui.select('Replication tasks', 'a');
  const release = api.hold('StartReplicationTask arn:task:a');
  await ui.click('Run full load');
  await ui.select('Replication tasks', 'b');
  release();
  await ui.settle();
  assert.deepEqual(ui.alerts().filter(a => a.startsWith('success')), []);
  await ui.click('Run full load');
  const starts = api.sent.filter(call => call.key.startsWith('StartReplicationTask'));
  assert.deepEqual(starts.map(call => call.input), [{ReplicationTaskArn: 'arn:task:a', StartReplicationTaskType: 'start-replication'},
    {ReplicationTaskArn: 'arn:task:b', StartReplicationTaskType: 'start-replication'}]);
  assert.deepEqual(ui.alerts(), ['success:Full load finished: stopped']);
  assert.deepEqual(ui.statistics(), ['b']);
});

test('a list that matches nothing shows an empty table and a failing list keeps its own error', async () => {
  const api = migrations({failInstances: true});
  const ui = await panel(api.request);
  assert.deepEqual(ui.rows('Serverless replications'), []);
  assert.deepEqual(ui.alerts(), ['error:HTTP 500']);
  assert.deepEqual(ui.rows('Replication tasks'), ['a', 'b']);
});

test('Next twice walks the task pages with the returned markers', async () => {
  const more = ['c', 'd', 'e'].map(name => ({ReplicationTaskArn: 'arn:task:' + name, ReplicationTaskIdentifier: name, Status: 'ready'}));
  const api = migrations({more, page: 2});
  const ui = await panel(api.request);
  assert.deepEqual(ui.rows('Replication tasks'), ['a', 'b']);
  await ui.click('Next', 2);
  assert.deepEqual(ui.rows('Replication tasks'), ['c', 'd']);
  await ui.click('Next', 2);
  assert.deepEqual(ui.rows('Replication tasks'), ['e']);
  await ui.click('Previous', 2);
  assert.deepEqual(ui.rows('Replication tasks'), ['c', 'd']);
  assert.deepEqual(api.sent.filter(call => call.key.startsWith('DescribeReplicationTasks')).map(call => call.input.Marker), [undefined, '2', '4', '2']);
});

test('paging the task list keeps the selected task and its statistics', async () => {
  const api = migrations({page: 1});
  api.ran.add('a');
  const ui = await panel(api.request);
  assert.deepEqual(ui.rows('Replication tasks'), ['a']);
  await ui.select('Replication tasks', 'a');
  assert.deepEqual(ui.statistics(), ['a']);
  await ui.click('Next', 2);
  assert.deepEqual(ui.rows('Replication tasks'), ['b']);
  assert.deepEqual(ui.statistics(), ['a']);
});
