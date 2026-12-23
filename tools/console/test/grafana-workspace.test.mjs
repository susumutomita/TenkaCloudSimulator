import assert from 'node:assert/strict';
import test from 'node:test';
import {configurationText, createPermissionView, createSequencer, emptyPanelText, grafanaPageSize, grafanaWorkspace, grafanaWorkspaceOperations, listPermissionPage, listUpgrades,
  parseConfiguration, readConfiguration, readPanel, saveConfiguration, updatePermission, userProblem} from '../src/grafana-workspace.mjs';

const region = 'us-east-1', id = 'g-0123456789';
const service = {model: 'grafana', operations: [...grafanaWorkspaceOperations, 'DescribeWorkspace']};
const user = n => '0000000' + n + '-1111-2222-3333-444455556666';
const entry = (n, role = 'VIEWER', type = 'SSO_USER') => ({role, user: {id: user(n), type}});

function recorder(...answers) {
  const calls = [];
  const request = async (path, options) => {
    calls.push({path, ...options});
    const answer = answers.shift();
    if (!answer) throw Error('unexpected request ' + path);
    return {ok: answer.status < 400, status: answer.status, text: async () => answer.text ?? JSON.stringify(answer.body)};
  };
  return {request, calls};
}

// A request whose answers the test releases one by one, in any order.
function deferred() {
  const waiting = [];
  const request = (path, options) => new Promise((resolve, reject) => {
    const call = {path, signal: options.signal, answer: body => resolve({ok: true, status: 200, text: async () => JSON.stringify(body)}), fail: reject};
    waiting.push(call);
  });
  return {request, waiting};
}

const settle = () => new Promise(resolve => setImmediate(resolve));

test('only a workspace with every panel operation bound gets the panel', () => {
  assert.deepEqual(grafanaWorkspace(service, {kind: 'workspace'}, {id}), {id});
  for (const operation of grafanaWorkspaceOperations)
    assert.equal(grafanaWorkspace({...service, operations: service.operations.filter(name => name !== operation)}, {kind: 'workspace'}, {id}), null, operation);
  assert.equal(grafanaWorkspace({...service, model: 'amp'}, {kind: 'workspace'}, {id}), null);
  assert.equal(grafanaWorkspace(service, {kind: 'other'}, {id}), null);
  assert.equal(grafanaWorkspace(service, {kind: 'workspace'}, null), null);
  for (const bad of ['g-012345678', 'g-0123456789a', 'G-0123456789', 'g-012345678Z', '../x', undefined])
    assert.equal(grafanaWorkspace(service, {kind: 'workspace'}, {id: bad}), null, String(bad));
});

test('a user or group ID must match the documented pattern', () => {
  for (const good of [user(1), '0123456789-' + user(1), 'ABCDEF0123-ABCDEF01-AAAA-BBBB-CCCC-DDDDEEEEFFFF', ' ' + user(1) + ' '])
    assert.equal(userProblem(good), '', good);
  for (const bad of ['', 'has space', 'k@x', user(1).slice(1), user(1) + '7', 'g' + user(1).slice(1), '012345678-' + user(1), undefined])
    assert.equal(userProblem(bad), 'pattern', String(bad));
});

test('the stored configuration string is read into the two documented options and written back as one object', () => {
  assert.deepEqual(parseConfiguration('{}'), {pluginAdminEnabled: false, unifiedAlertingEnabled: false});
  assert.deepEqual(parseConfiguration('{"plugins":{"pluginAdminEnabled":true}}'), {pluginAdminEnabled: true, unifiedAlertingEnabled: false});
  assert.deepEqual(parseConfiguration('{"unifiedAlerting":{"enabled":true},"plugins":{"pluginAdminEnabled":false}}'), {pluginAdminEnabled: false, unifiedAlertingEnabled: true});
  for (const bad of ['', 'x', '[]', 'null', '"{}"', '3']) assert.throws(() => parseConfiguration(bad), /Invalid workspace configuration/, bad);
  assert.equal(configurationText(true, false), '{"plugins":{"pluginAdminEnabled":true},"unifiedAlerting":{"enabled":false}}');
  assert.deepEqual(parseConfiguration(configurationText(false, true)), {pluginAdminEnabled: false, unifiedAlertingEnabled: true});
});

test('a save answered with HTTP 202 and an empty body, or 204, is followed by a read of the stored configuration', async () => {
  for (const answer of [{status: 202, text: '{}'}, {status: 202, text: ''}, {status: 204, text: ''}]) {
    const {request, calls} = recorder(answer, {status: 200, body: {configuration: '{"plugins":{"pluginAdminEnabled":true}}', grafanaVersion: '12.4'}});
    const stored = await saveConfiguration(request, region, id, configurationText(true, false), '12.4', undefined);
    assert.deepEqual(stored, {text: '{"plugins":{"pluginAdminEnabled":true}}', grafanaVersion: '12.4', pluginAdminEnabled: true, unifiedAlertingEnabled: false});
    assert.equal(calls[0].method, 'PUT'); assert.equal(calls[0].path, '/workspaces/' + id + '/configuration');
    assert.deepEqual(JSON.parse(calls[0].body), {configuration: '{"plugins":{"pluginAdminEnabled":true},"unifiedAlerting":{"enabled":false}}', grafanaVersion: '12.4'});
    assert.equal(calls[0].headers['X-Simulator-Service'], 'grafana'); assert.equal(calls[0].headers['X-Simulator-Region'], region);
    assert.equal(calls[1].method, 'GET'); assert.equal(calls[1].body, undefined);
  }
  const kept = recorder({status: 202, text: ''}, {status: 200, body: {configuration: '{}', grafanaVersion: '9.4'}});
  await saveConfiguration(kept.request, region, id, '{}', '', undefined);
  assert.deepEqual(JSON.parse(kept.calls[0].body), {configuration: '{}'}, 'no version is sent unless one was chosen');
});

test('a refused save shows the service message and reads nothing; a damaged answer is refused', async () => {
  const refused = recorder({status: 400, body: {message: 'A workspace cannot be downgraded.'}});
  await assert.rejects(saveConfiguration(refused.request, region, id, '{}', '9.4'), /cannot be downgraded/);
  assert.equal(refused.calls.length, 1);
  await assert.rejects(readConfiguration(recorder({status: 500, text: ''}).request, region, id), /HTTP 500/);
  await assert.rejects(readConfiguration(recorder({status: 200, text: 'not json'}).request, region, id), /unreadable/);
  await assert.rejects(readConfiguration(recorder({status: 200, body: {configuration: '{}'}}).request, region, id), /Invalid workspace configuration/);
  await assert.rejects(readConfiguration(recorder({status: 200, body: {configuration: '[]', grafanaVersion: '9.4'}}).request, region, id), /Invalid workspace configuration/);
  await assert.rejects(readConfiguration(recorder({status: 200, text: 'null'}).request, region, id), /Invalid workspace configuration/);
  await assert.rejects(readConfiguration(recorder().request, region, '../x'), /Invalid workspace ID/);
});

test('the upgrade list follows nextToken to the end and refuses a repeated or empty-page token', async () => {
  const {request, calls} = recorder({status: 200, body: {grafanaVersions: ['10.4'], nextToken: 'a b'}}, {status: 200, body: {grafanaVersions: ['12.4']}});
  assert.deepEqual(await listUpgrades(request, region, id), ['10.4', '12.4']);
  assert.equal(calls[0].path, '/versions?workspace-id=' + id);
  assert.equal(calls[1].path, '/versions?workspace-id=' + id + '&nextToken=a%20b');
  assert.deepEqual(await listUpgrades(recorder({status: 200, body: {grafanaVersions: []}}).request, region, id), []);
  await assert.rejects(listUpgrades(recorder({status: 200, body: {grafanaVersions: ['10.4'], nextToken: 't'}}, {status: 200, body: {grafanaVersions: ['12.4'], nextToken: 't'}}).request, region, id), /continuation token/);
  await assert.rejects(listUpgrades(recorder({status: 200, body: {grafanaVersions: [], nextToken: 't'}}).request, region, id), /continuation token/);
  await assert.rejects(listUpgrades(recorder({status: 200, body: {}}).request, region, id), /Invalid Grafana version list/);
  await assert.rejects(listUpgrades(recorder({status: 200, body: {grafanaVersions: [12.4]}}).request, region, id), /Invalid Grafana version list/);
  await assert.rejects(listUpgrades(recorder().request, region, 'g-1'), /Invalid workspace ID/);
});

test('a permission page is requested with the page size and token and validated', async () => {
  const {request, calls} = recorder({status: 200, body: {permissions: [entry(1, 'ADMIN'), entry(2, 'EDITOR', 'SSO_GROUP')], nextToken: 't/1'}});
  const page = await listPermissionPage(request, region, id, 'p+0');
  assert.equal(calls[0].path, '/workspaces/' + id + '/permissions?maxResults=' + grafanaPageSize + '&nextToken=p%2B0');
  assert.deepEqual(page, {nextToken: 't/1', permissions: [{role: 'ADMIN', type: 'SSO_USER', id: user(1), key: 'SSO_USER ' + user(1)}, {role: 'EDITOR', type: 'SSO_GROUP', id: user(2), key: 'SSO_GROUP ' + user(2)}]});
  for (const body of [{}, {permissions: [{role: 'OWNER', user: {id: user(1), type: 'SSO_USER'}}]}, {permissions: [{role: 'ADMIN', user: {id: user(1), type: 'SAML'}}]},
    {permissions: [{role: 'ADMIN', user: {id: '', type: 'SSO_USER'}}]}, {permissions: [{role: 'ADMIN'}]}, {permissions: [null]}])
    await assert.rejects(listPermissionPage(recorder({status: 200, body}).request, region, id), /Invalid workspace permission list/, JSON.stringify(body));
  await assert.rejects(listPermissionPage(recorder({status: 200, body: {permissions: [], nextToken: 't'}}).request, region, id), /continuation token/);
  await assert.rejects(listPermissionPage(recorder({status: 200, body: {permissions: [entry(1)], nextToken: 7}}).request, region, id), /continuation token/);
  await assert.rejects(listPermissionPage(recorder({status: 404, body: {message: 'The workspace does not exist in this Region.'}}).request, region, id), /does not exist/);
});

test('an instruction error that arrives with HTTP 200 is shown, and an unknown instruction is never sent', async () => {
  const added = recorder({status: 200, body: {errors: []}});
  await updatePermission(added.request, region, id, 'ADD', 'EDITOR', 'SSO_GROUP', ' ' + user(1) + ' ');
  assert.equal(added.calls[0].method, 'PATCH'); assert.equal(added.calls[0].path, '/workspaces/' + id + '/permissions');
  assert.deepEqual(JSON.parse(added.calls[0].body), {updateInstructionBatch: [{action: 'ADD', role: 'EDITOR', users: [{id: user(1), type: 'SSO_GROUP'}]}]});
  await assert.rejects(updatePermission(recorder({status: 200, body: {errors: [{code: 409, message: 'SSO_USER x already has the ADMIN role in this workspace; revoke it before adding another.', causedBy: {}}]}}).request, region, id, 'ADD', 'EDITOR', 'SSO_USER', user(1)), /already has the ADMIN role/);
  await assert.rejects(updatePermission(recorder({status: 200, body: {errors: [{code: 404}]}}).request, region, id, 'REVOKE', 'EDITOR', 'SSO_USER', user(1)), /was refused/);
  await assert.rejects(updatePermission(recorder({status: 200, body: {}}).request, region, id, 'ADD', 'EDITOR', 'SSO_USER', user(1)), /Invalid workspace permission response/);
  await assert.rejects(updatePermission(recorder({status: 403, body: {message: 'IAM evaluation: explicit-deny'}}).request, region, id, 'ADD', 'EDITOR', 'SSO_USER', user(1)), /explicit-deny/);
  for (const [action, role, type] of [['REPLACE', 'ADMIN', 'SSO_USER'], ['ADD', 'OWNER', 'SSO_USER'], ['ADD', 'ADMIN', 'SAML']]) {
    const never = recorder();
    await assert.rejects(updatePermission(never.request, region, id, action, role, type, user(1)), /Unknown workspace permission instruction/);
    assert.equal(never.calls.length, 0);
  }
});

test('the permission view keeps the first page tokenless and pages forward twice and back with the stored tokens', async () => {
  const {request, calls} = recorder(
    {status: 200, body: {permissions: [entry(1)], nextToken: 'second'}}, {status: 200, body: {permissions: [entry(2)], nextToken: 'third'}},
    {status: 200, body: {permissions: [entry(3)]}}, {status: 200, body: {permissions: [entry(2)], nextToken: 'third-b'}},
    {status: 200, body: {permissions: [entry(1)], nextToken: 'second-b'}}, {status: 200, body: {permissions: [entry(2)]}});
  const states = [];
  const view = createPermissionView(request, region, id, state => states.push(state));
  const base = '/workspaces/' + id + '/permissions?maxResults=' + grafanaPageSize;
  await view.load();
  assert.deepEqual([states.at(-1).page, states.at(-1).hasNext, states.at(-1).items[0].id, states.at(-1).loading], [0, true, user(1), false]);
  await view.previous();
  assert.equal(calls.length, 1, 'the first page has no previous page');
  await view.next(); await view.next();
  assert.deepEqual([states.at(-1).page, states.at(-1).hasNext, states.at(-1).items[0].id], [2, false, user(3)]);
  await view.next();
  assert.equal(calls.length, 3, 'the last page has no next page');
  await view.previous(); await view.previous();
  assert.deepEqual([states.at(-1).page, states.at(-1).items[0].id], [0, user(1)]);
  // The token a page returned last time opens the next page, not an older token.
  await view.next();
  assert.deepEqual(calls.map(call => call.path), [base, base + '&nextToken=second', base + '&nextToken=third', base + '&nextToken=second', base, base + '&nextToken=second-b']);
  assert.deepEqual([states.at(-1).page, states.at(-1).hasNext], [1, false]);
});

test('a refresh reloads the current page and a failed page keeps its own error beside the rows already shown', async () => {
  const {request, calls} = recorder({status: 200, body: {permissions: [entry(1)], nextToken: 'second'}}, {status: 200, body: {permissions: [entry(2)]}},
    {status: 200, body: {permissions: [entry(2), entry(4)]}}, {status: 403, body: {message: 'IAM evaluation: explicit-deny'}}, {status: 200, body: {permissions: [entry(4)]}});
  let state;
  const view = createPermissionView(request, region, id, next => {state = next;});
  await view.load(); await view.next(); await view.refresh();
  assert.equal(calls[2].path, calls[1].path);
  assert.deepEqual([state.page, state.items.length, state.error], [1, 2, '']);
  await view.refresh();
  assert.deepEqual([state.page, state.items.length, state.error, state.loading], [1, 2, 'IAM evaluation: explicit-deny', false]);
  await view.refresh();
  assert.deepEqual([state.items.length, state.error], [1, ''], 'a later success clears the list error it replaces');
});

test('a slow answer for an earlier load never replaces a newer one, and nothing is shown after dispose', async () => {
  const {request, waiting} = deferred();
  const states = [];
  const view = createPermissionView(request, region, id, state => states.push(state));
  const first = view.load();
  const second = view.refresh();
  assert.equal(waiting.length, 2);
  assert.equal(waiting[0].signal.aborted, true, 'starting a newer load aborts the earlier request');
  assert.equal(waiting[1].signal.aborted, false);
  waiting[1].answer({permissions: [entry(2, 'ADMIN')]});
  await second;
  waiting[0].answer({permissions: [entry(1)]});
  await first; await settle();
  assert.deepEqual([states.at(-1).items.length, states.at(-1).items[0].id, states.at(-1).loading], [1, user(2), false]);

  const count = states.length;
  const third = view.refresh();
  view.dispose();
  assert.equal(waiting[2].signal.aborted, true, 'leaving the workspace aborts its load');
  waiting[2].answer({permissions: [entry(3)]});
  await third; await settle();
  assert.equal(states.length, count + 1, 'only the loading notice was sent before dispose');
  assert.equal(states.at(-1).items[0].id, user(2));

  // A failure of the earlier load is dropped the same way.
  const again = deferred();
  const seen = [];
  const other = createPermissionView(again.request, region, id, state => seen.push(state));
  const slow = other.load(), fast = other.refresh();
  again.waiting[1].answer({permissions: []});
  await fast;
  again.waiting[0].fail(Error('network down'));
  await slow; await settle();
  assert.deepEqual([seen.at(-1).error, seen.at(-1).loading], ['', false]);
});

test('an empty chart says that the query returned nothing, not that no sample exists', async () => {
  const panel = {user: user(1), prometheus: 'ws-1', query: 'up == 0', range: {minutes: 15, step: 15}};
  const read = series => readPanel(async () => new Response(JSON.stringify({series, role: 'VIEWER'})), region, id, panel, 0);
  const english = text => text;
  assert.equal(emptyPanelText((await read([])).series, english), 'The query returned no series in this time range');
  const infinite = await read([{labels: {job: 'a'}, points: [[0, '+Inf']]}]);
  assert.match(emptyPanelText(infinite.series, english), /all are NaN or infinite/);
});

test('the sequencer reports the latest task only', async () => {
  const sequencer = createSequencer();
  let release;
  const old = sequencer.run(signal => new Promise(resolve => {release = () => resolve(signal.aborted);}));
  const fresh = await sequencer.run(async () => 'new');
  release();
  assert.deepEqual(fresh, {value: 'new'});
  assert.deepEqual(await old, {stale: true});
  assert.equal((await sequencer.run(async () => { throw Error('boom'); })).error.message, 'boom');
  const cancelled = sequencer.run(() => new Promise(resolve => setImmediate(() => resolve('late'))));
  sequencer.cancel();
  assert.deepEqual(await cancelled, {stale: true});
});
