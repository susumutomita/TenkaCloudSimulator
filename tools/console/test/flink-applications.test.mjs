import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import {createRequire} from 'node:module';
import test from 'node:test';
import {fileURLToPath} from 'node:url';
import {createInput, deleteApplication, errorMessage, flinkCall, flinkOperations, flinkPages, flinkRuntimes, flinkPanel, lastStart, readBody, updateRole, updateRuntime, upgradeTargets, validApplicationName, validRole} from '../src/flink-applications.mjs';

// A fake request that records calls and answers from a script.
function fake(answers) {
  const calls = [];
  const request = async (path, init) => {
    const operation = init.headers['X-Amz-Target'].split('.')[1];
    const input = JSON.parse(init.body);
    calls.push({path, operation, input, headers: init.headers});
    const answer = answers[operation](input, calls.length);
    return {ok: answer.status === undefined || answer.status < 400, status: answer.status ?? 200, text: async () => answer.text ?? JSON.stringify(answer.body ?? {})};
  };
  return {request, calls};
}

test('the panel needs the model and every operation it calls', () => {
  const service = {model: 'kinesisanalyticsv2', operations: [...flinkOperations, 'TagResource']};
  assert.equal(flinkPanel(service), true);
  for (const operation of flinkOperations) assert.equal(flinkPanel({...service, operations: service.operations.filter(name => name !== operation)}), false, operation);
  assert.equal(flinkPanel({...service, model: 'kinesis'}), false);
  assert.equal(flinkPanel(undefined), false);
});

test('names and roles follow the official patterns', () => {
  assert.equal(validApplicationName('orders_1.v-2'), true);
  for (const bad of ['', 'a b', 'a/b', 'x'.repeat(129), undefined]) assert.equal(validApplicationName(bad), false, String(bad));
  assert.equal(validRole('arn:aws:iam::000000000000:role/r'), true);
  for (const bad of ['', 'role', undefined]) assert.equal(validRole(bad), false, String(bad));
  assert.deepEqual(createInput('a', 'FLINK-1_20', ' arn:aws:iam::000000000000:role/r '), {ApplicationName: 'a', RuntimeEnvironment: 'FLINK-1_20', ServiceExecutionRole: 'arn:aws:iam::000000000000:role/r'});
  const code = {ApplicationCodeConfiguration: {CodeContentType: 'ZIPFILE', CodeContent: {S3ContentLocation: {BucketARN: 'arn:aws:s3:::code', FileKey: 'job.jar'}}}};
  assert.deepEqual(createInput('a', 'FLINK-1_20', 'arn:x', 'code', 'job.jar').ApplicationConfiguration, code);
  assert.equal(createInput('a', 'ZEPPELIN-FLINK-3_0', 'arn:x', 'code', 'job.jar').ApplicationConfiguration, undefined);
  assert.throws(() => createInput('a', 'FLINK-1_20', 'arn:x', 'code', ''), /bucket and an object key/);
  assert.throws(() => createInput('a b', 'FLINK-1_20', 'arn:x'));
  assert.throws(() => createInput('a', 'FLINK-9', 'arn:x'));
  for (const closed of ['SQL-1_0', 'FLINK-1_6', 'FLINK-1_8', 'FLINK-1_11']) {
    assert.equal(flinkRuntimes.includes(closed), false, closed);
    assert.throws(() => createInput('a', closed, 'arn:aws:iam::000000000000:role/r'), /Unknown runtime/, closed);
  }
  assert.throws(() => createInput('a', 'FLINK-1_20', 'x'));
});

test('a call is a JSON 1.1 target request for the selected Region and an empty body is an empty answer', () => {
  assert.deepEqual(readBody(''), {});
  assert.deepEqual(readBody(undefined), {});
  assert.deepEqual(readBody('[1]'), {unreadable: true});
  assert.equal(errorMessage(400, readBody('{"__type":"X","message":"No."}')), 'No.');
  assert.equal(errorMessage(502, readBody('<html>')), 'HTTP 502');
  return (async () => {
    const {request, calls} = fake({DeleteApplication: () => ({status: 200, text: ''})});
    assert.deepEqual(await flinkCall(request, 'ap-northeast-1', 'DeleteApplication', {ApplicationName: 'a', CreateTimestamp: 1}), {});
    assert.equal(calls[0].headers['X-Amz-Target'], 'KinesisAnalytics_20180523.DeleteApplication');
    assert.equal(calls[0].headers['X-Simulator-Region'], 'ap-northeast-1');
    assert.equal(calls[0].headers['Content-Type'], 'application/x-amz-json-1.1');
    const refused = fake({DeleteApplication: () => ({status: 400, body: {message: 'Stale timestamp.'}})});
    await assert.rejects(flinkCall(refused.request, 'us-east-1', 'DeleteApplication', {}), /Stale timestamp\./);
    const html = fake({DeleteApplication: () => ({status: 200, text: '<html>'})});
    await assert.rejects(flinkCall(html.request, 'us-east-1', 'DeleteApplication', {}), /HTTP 200/);
  })();
});

test('a list follows every NextToken and stops when none is returned', async () => {
  const pages = {first: ['a', 'b'], t1: ['c'], t2: []};
  const {request, calls} = fake({ListApplications: input => {
    const key = input.NextToken ?? 'first';
    const next = {first: 't1', t1: 't2'}[key];
    return {body: {ApplicationSummaries: pages[key].map(ApplicationName => ({ApplicationName})), ...(next && {NextToken: next})}};
  }});
  const items = await flinkPages(request, 'us-east-1', 'ListApplications', {}, 'ApplicationSummaries');
  assert.deepEqual(items.map(item => item.ApplicationName), ['a', 'b', 'c']);
  assert.deepEqual(calls.map(call => call.input.NextToken), [undefined, 't1', 't2']);
  const broken = fake({ListApplications: () => ({body: {}})});
  await assert.rejects(flinkPages(broken.request, 'us-east-1', 'ListApplications', {}, 'ApplicationSummaries'), /Unexpected ListApplications response/);
  const endless = fake({ListApplications: () => ({body: {ApplicationSummaries: [], NextToken: 'again'}})});
  await assert.rejects(flinkPages(endless.request, 'us-east-1', 'ListApplications', {}, 'ApplicationSummaries'), /did not finish/);
});

test('delete sends the create timestamp that describe reported and update sends the current version', async () => {
  const {request, calls} = fake({
    DescribeApplication: () => ({body: {ApplicationDetail: {CreateTimestamp: 1700000000.123, ApplicationVersionId: 3}}}),
    DeleteApplication: () => ({text: ''}),
    UpdateApplication: input => ({body: {ApplicationDetail: {ApplicationVersionId: input.CurrentApplicationVersionId + 1}}}),
  });
  await deleteApplication(request, 'us-east-1', 'a');
  assert.deepEqual(calls.map(call => call.operation), ['DescribeApplication', 'DeleteApplication']);
  assert.deepEqual(calls[1].input, {ApplicationName: 'a', CreateTimestamp: 1700000000.123});
  assert.deepEqual(await updateRole(request, 'us-east-1', 'a', ' arn:aws:iam::000000000000:role/new '), {ApplicationVersionId: 4});
  assert.deepEqual(calls[3].input, {ApplicationName: 'a', CurrentApplicationVersionId: 3, ServiceExecutionRoleUpdate: 'arn:aws:iam::000000000000:role/new'});
  await assert.rejects(deleteApplication(request, 'us-east-1', 'a b'));
  await assert.rejects(updateRole(request, 'us-east-1', 'a', 'role'));
  const odd = fake({DescribeApplication: () => ({body: {ApplicationDetail: {}}})});
  await assert.rejects(deleteApplication(odd.request, 'us-east-1', 'a'), /Invalid application detail/);
  await assert.rejects(updateRole(odd.request, 'us-east-1', 'a', 'arn:x'), /Invalid application detail/);
});

// The panel is compiled from its JSX and driven through a small hooks stub that
// keeps state between renders, runs each effect once after the first render and
// turns elements into plain trees, so selections, input changes and clicks run
// the panel's own handlers. It is not a browser test.
async function panel(request) {
  const {transformSync} = createRequire(import.meta.url)('esbuild');
  const source = readFileSync(fileURLToPath(new URL('../src/flink-applications.jsx', import.meta.url)), 'utf8');
  const code = transformSync(source, {loader: 'jsx', format: 'cjs', target: 'es2022'}).code;
  const helpers = await import('../src/flink-applications.mjs');
  const slots = [];
  const effects = [];
  let slot = 0;
  const react = {
    createElement: (type, props, ...children) => ({type, props: {...props, children: children.flat()}}),
    Fragment: 'fragment',
    useState(initial) {
      const at = slot++;
      if (!(at in slots)) slots[at] = initial;
      return [slots[at], next => { slots[at] = typeof next === 'function' ? next(slots[at]) : next; }];
    },
    useRef(initial) {
      const at = slot++;
      if (!(at in slots)) slots[at] = {current: initial};
      return slots[at];
    },
    useCallback: callback => callback,
    useEffect(effect) {
      const at = slot++;
      if (!(at in slots)) { slots[at] = true; effects.push(effect); }
    },
  };
  const module = {exports: {}};
  Function('require', 'module', 'exports', code)(name => {
    if (name === 'react') return react;
    if (name === './flink-applications.mjs') return helpers;
    if (name === './selectable-table.jsx') return {__esModule: true, default: 'table'};
    assert.match(name, /^@cloudscape-design\/components\/[a-z-]+$/);
    return {__esModule: true, default: name.split('/').pop()};
  }, module, module.exports);
  const render = () => { slot = 0; return module.exports.default({region: 'us-east-1', request, t: english => english}); };
  const find = (node, match, out = []) => {
    if (Array.isArray(node)) node.forEach(item => find(item, match, out));
    else if (node && typeof node === 'object') {
      if (match(node)) out.push(node);
      for (const key of ['children', 'header', 'empty']) find(node.props?.[key], match, out);
    }
    return out;
  };
  const label = node => node.props.children.filter(item => typeof item === 'string').join('');
  const settle = async () => { for (let i = 0; i < 10; i++) await new Promise(resolve => setTimeout(resolve, 0)); };
  render();
  effects.splice(0).forEach(effect => effect());
  await settle();
  return {
    alerts: () => find(render(), node => node.type === 'alert').map(node => ({type: node.props.type, message: label(node)})),
    start: () => find(render(), node => node.type === 'div').map(label).find(text => text.startsWith('Last start: ')),
    versions: () => find(render(), node => node.type === 'div').map(label).find(text => text.startsWith('Versions of ')),
    async select(name) {
      const table = find(render(), node => node.type === 'table')[0];
      table.props.onSelectionChange({detail: {selectedItems: [table.props.items.find(item => item.ApplicationName === name)]}});
      await settle();
    },
    async type(fieldLabel, value) {
      const field = find(render(), node => node.type === 'form-field' && node.props.label === fieldLabel)[0];
      find(field, node => node.type === 'input')[0].props.onChange({detail: {value}});
      await settle();
    },
    async click(name) {
      const button = find(render(), node => node.type === 'button').find(node => label(node) === name);
      assert.ok(button && !button.props.disabled, name);
      button.props.onClick();
      await settle();
    },
  };
}

test('a stored SQL application shows no versions and no error alert, and a started application shows why its start failed', async () => {
  const sent = [];
  const starts = [];
  const applications = [
    {ApplicationName: 'legacy', RuntimeEnvironment: 'SQL-1_0', ApplicationStatus: 'READY', ApplicationVersionId: 1},
    {ApplicationName: 'stream', RuntimeEnvironment: 'FLINK-1_20', ApplicationStatus: 'READY', ApplicationVersionId: 1},
  ];
  const request = async (_path, init) => {
    const operation = init.headers['X-Amz-Target'].split('.')[1];
    const input = JSON.parse(init.body);
    sent.push(operation + ' ' + (input.ApplicationName ?? ''));
    const answer = {
      ListApplications: () => ({body: {ApplicationSummaries: applications}}),
      // What the simulator answers for a SQL application.
      ListApplicationVersions: () => input.ApplicationName === 'legacy'
        ? {status: 400, body: {__type: 'UnsupportedOperationException', message: 'Application versions are supported only for Managed Service for Apache Flink, not for the SQL runtime SQL-1_0.'}}
        : {body: {ApplicationVersionSummaries: [{ApplicationVersionId: 1, ApplicationStatus: 'READY'}]}},
      DescribeApplication: () => ({body: {ApplicationDetail: {ApplicationVersionId: 1, CreateTimestamp: 1}}}),
      UpdateApplication: () => ({body: {ApplicationDetail: {ApplicationVersionId: 2}}}),
      StartApplication: () => { starts.push({OperationId: 'op1'}); return {body: {OperationId: 'op1'}}; },
      ListApplicationOperations: () => ({body: {ApplicationOperationInfoList: starts}}),
      DescribeApplicationOperation: () => ({body: {ApplicationOperationInfoDetails: {OperationStatus: 'FAILED', EndTime: 0, OperationFailureDetails: {ErrorInfo: {ErrorString: 'No engine.'}}}}}),
    }[operation]();
    return {ok: (answer.status ?? 200) < 400, status: answer.status ?? 200, text: async () => JSON.stringify(answer.body)};
  };
  const ui = await panel(request);
  assert.deepEqual(sent.splice(0), ['ListApplications ']);
  await ui.select('legacy');
  assert.deepEqual(ui.alerts(), []);
  assert.equal(ui.versions(), 'Versions of legacy: -');
  await ui.type('New execution role ARN (creates a new version)', 'arn:aws:iam::000000000000:role/new');
  await ui.click('Update role');
  assert.deepEqual(ui.alerts(), [{type: 'success', message: 'Version created'}]);
  assert.equal(ui.versions(), 'Versions of legacy: -');
  assert.deepEqual(sent.splice(0), ['DescribeApplication legacy', 'UpdateApplication legacy', 'ListApplications ']);
  await ui.select('stream');
  assert.deepEqual(ui.alerts(), []);
  assert.equal(ui.versions(), 'Versions of stream: 1');
  assert.equal(ui.start(), 'Last start: -');
  assert.deepEqual(sent.splice(0), ['ListApplicationVersions stream', 'ListApplicationOperations stream']);
  await ui.click('Start application');
  assert.deepEqual(ui.alerts(), []);
  assert.equal(ui.start(), 'Last start: FAILED 1970-01-01T00:00:00.000Z No engine.');
  const denied = fake({ListApplicationOperations: () => ({status: 403, body: {message: 'Not authorized.'}})});
  assert.equal(await lastStart(denied.request, 'us-east-1', applications[1]), 'Not authorized.');
});

test('upgrade targets are the other Flink runtimes; Studio and SQL applications have none', () => {
  assert.deepEqual(upgradeTargets('FLINK-1_15'), ['FLINK-1_20', 'FLINK-1_19', 'FLINK-1_18', 'FLINK-1_13']);
  for (const target of upgradeTargets('FLINK-1_20')) assert.match(target, /^FLINK-/);
  for (const closed of ['FLINK-1_6', 'FLINK-1_8', 'FLINK-1_11']) assert.equal(upgradeTargets('FLINK-1_20').includes(closed), false, closed);
  for (const from of ['ZEPPELIN-FLINK-3_0', 'SQL-1_0', '', undefined]) assert.deepEqual(upgradeTargets(from), [], String(from));
});

test('an upgrade reads the current version and runtime and sends RuntimeEnvironmentUpdate', async () => {
  const {request, calls} = fake({
    DescribeApplication: () => ({body: {ApplicationDetail: {ApplicationName: 'app', ApplicationVersionId: 4, RuntimeEnvironment: 'FLINK-1_15'}}}),
    UpdateApplication: input => ({body: {ApplicationDetail: {ApplicationName: 'app', ApplicationVersionId: input.CurrentApplicationVersionId + 1, RuntimeEnvironment: input.RuntimeEnvironmentUpdate}}}),
  });
  const detail = await updateRuntime(request, 'us-east-1', 'app', 'FLINK-1_20');
  assert.equal(detail.RuntimeEnvironment, 'FLINK-1_20');
  assert.deepEqual(calls.map(call => call.operation), ['DescribeApplication', 'UpdateApplication']);
  assert.deepEqual(calls[1].input, {ApplicationName: 'app', CurrentApplicationVersionId: 4, RuntimeEnvironmentUpdate: 'FLINK-1_20'});
  await assert.rejects(updateRuntime(request, 'us-east-1', 'app', 'FLINK-1_15'), /cannot be upgraded/);
  await assert.rejects(updateRuntime(request, 'us-east-1', 'app', 'ZEPPELIN-FLINK-3_0'), /cannot be upgraded/);
  await assert.rejects(updateRuntime(request, 'us-east-1', 'a b', 'FLINK-1_20'), /Invalid application name/);
  assert.equal(calls.filter(call => call.operation === 'UpdateApplication').length, 1);
});

test('an upgrade of a Studio application is not sent, and an API refusal is reported', async () => {
  const studio = fake({DescribeApplication: () => ({body: {ApplicationDetail: {ApplicationName: 'nb', ApplicationVersionId: 1, RuntimeEnvironment: 'ZEPPELIN-FLINK-3_0'}}})});
  await assert.rejects(updateRuntime(studio.request, 'us-east-1', 'nb', 'FLINK-1_20'), /cannot be upgraded/);
  assert.deepEqual(studio.calls.map(call => call.operation), ['DescribeApplication']);
  const refused = fake({
    DescribeApplication: () => ({body: {ApplicationDetail: {ApplicationName: 'app', ApplicationVersionId: 2, RuntimeEnvironment: 'FLINK-1_18'}}}),
    UpdateApplication: () => ({status: 400, body: {__type: 'ConcurrentModificationException', message: 'CurrentApplicationVersionId 2 is not the current version 3 of the application.'}}),
  });
  await assert.rejects(updateRuntime(refused.request, 'us-east-1', 'app', 'FLINK-1_20'), /not the current version/);
  const other = fake({DescribeApplication: () => ({body: {ApplicationDetail: {ApplicationName: 'other', ApplicationVersionId: 2, RuntimeEnvironment: 'FLINK-1_18'}}})});
  await assert.rejects(updateRuntime(other.request, 'us-east-1', 'app', 'FLINK-1_20'), /Invalid application detail/);
});
