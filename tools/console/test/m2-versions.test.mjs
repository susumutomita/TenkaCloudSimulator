import test from 'node:test';
import assert from 'node:assert/strict';
import {Controller, OPERATIONS, PAGE_SIZE, call, collectPages, isoTime, parseBody, prettyDefinition, rememberToken, withToken} from '../src/m2-versions.mjs';

const ok = body => ({ok: true, status: 200, text: async () => body === undefined ? '' : JSON.stringify(body)});
const fail = (status, body) => ({ok: false, status, text: async () => body === undefined ? '' : JSON.stringify(body)});

// deferred lets a test decide the order in which responses arrive.
function deferred() {
  let resolve;
  const promise = new Promise(r => { resolve = r; });
  return {promise, resolve};
}

// fakeService answers from a handler keyed by "METHOD path" and records calls.
function fakeService(handler) {
  const calls = [];
  const request = async (path, options) => {
    calls.push({path, method: options.method, headers: options.headers, signal: options.signal});
    return handler(options.method + ' ' + path, options);
  };
  return {request, calls};
}

const flush = () => new Promise(r => setTimeout(r, 0));

test('the panel names the operations it needs', () => {
  assert.deepEqual(OPERATIONS, ['ListApplications', 'ListApplicationVersions', 'GetApplicationVersion',
  'GetApplication', 'ListEnvironments', 'ListDeployments', 'CreateDeployment', 'StartApplication', 'StopApplication',
  'ListBatchJobDefinitions', 'StartBatchJob', 'ListBatchJobExecutions', 'CancelBatchJobExecution']);
  assert.equal(PAGE_SIZE, 10);
});

test('parseBody treats an empty body, such as a 204, as an empty object', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody(' \n'), {});
  assert.deepEqual(parseBody('{"a":1}'), {a: 1});
});

test('call sends the service and Region headers and reports API errors, including an empty error body', async () => {
  const {request, calls} = fakeService(key => key.endsWith('/applications') ? ok() : fail(404, {message: 'no such application'}));
  assert.deepEqual(await call(request, 'ap-northeast-1', 'GET', '/applications'), {});
  assert.equal(calls[0].headers['X-Simulator-Service'], 'm2');
  assert.equal(calls[0].headers['X-Simulator-Region'], 'ap-northeast-1');
  await assert.rejects(call(request, 'us-east-1', 'GET', '/applications/x/versions'), /no such application/);
  const empty = fakeService(() => fail(500));
  await assert.rejects(call(empty.request, 'us-east-1', 'GET', '/x'), /HTTP 500/);
  const garbled = fakeService(() => ({ok: false, status: 502, text: async () => '<html>'}));
  await assert.rejects(call(garbled.request, 'us-east-1', 'GET', '/x'), /HTTP 502/);
});

test('collectPages follows two next tokens and refuses a repeated token', async () => {
  const pages = {undefined: {applications: [{applicationId: 'a'}], nextToken: 't1'}, t1: {applications: [{applicationId: 'b'}], nextToken: 't2'}, t2: {applications: [{applicationId: 'c'}]}};
  const asked = [];
  const items = await collectPages(async token => { asked.push(token); return pages[token]; }, 'applications');
  assert.deepEqual(items.map(a => a.applicationId), ['a', 'b', 'c']);
  assert.deepEqual(asked, [undefined, 't1', 't2']);
  await assert.rejects(collectPages(async () => ({applications: [], nextToken: 'x'}), 'applications'), /repeated/);
  assert.deepEqual(await collectPages(async () => ({}), 'applications'), []);
  assert.equal(withToken('/applications', undefined), '/applications');
  assert.equal(withToken('/p', 'a b', 10), '/p?maxResults=10&nextToken=a%20b');
});

test('rememberToken keeps the first page tokenless and stores each next token at the next index', () => {
  let tokens = rememberToken([undefined], 0, 'n1');
  assert.deepEqual(tokens, [undefined, 'n1']);
  tokens = rememberToken(tokens, 1, 'n2');
  assert.deepEqual(tokens, [undefined, 'n1', 'n2']);
  assert.deepEqual(rememberToken(tokens, 0, 'n1'), [undefined, 'n1']);
  assert.deepEqual(rememberToken(tokens, 1, undefined), [undefined, 'n1']);
});

test('isoTime and prettyDefinition format what the API returns', () => {
  assert.equal(isoTime(1793966400.123), '2026-11-06T12:00:00.123Z');
  assert.equal(isoTime('x'), '');
  assert.equal(isoTime(undefined), '');
  assert.equal(prettyDefinition('{"a":1}'), '{\n  "a": 1\n}');
  assert.equal(prettyDefinition('not json'), 'not json');
  assert.equal(prettyDefinition(undefined), '');
});

test('the application list follows every page and reports a failure in its own section', async () => {
  const {request} = fakeService(key => key === 'GET /applications' ? ok({applications: [{applicationId: 'a1', name: 'one'}], nextToken: 'p2'})
    : key === 'GET /applications?nextToken=p2' ? ok({applications: [{applicationId: 'a2', name: 'two'}]}) : fail(500, {message: 'boom'}));
  const c = new Controller(request, 'us-east-1', () => {});
  await c.loadApps();
  assert.deepEqual(c.state.apps.items.map(a => a.applicationId), ['a1', 'a2']);
  const broken = new Controller(fakeService(() => fail(403, {message: 'denied'})).request, 'us-east-1', () => {});
  await broken.loadApps();
  assert.equal(broken.state.apps.error, 'denied');
  assert.deepEqual(broken.state.apps.items, []);
});

test('versions page forward twice with stored tokens and back to the tokenless first page', async () => {
  const pages = {
    'GET /applications/a1/versions?maxResults=10': {applicationVersions: [{applicationVersion: 1}], nextToken: '10'},
    'GET /applications/a1/versions?maxResults=10&nextToken=10': {applicationVersions: [{applicationVersion: 11}], nextToken: '20'},
    'GET /applications/a1/versions?maxResults=10&nextToken=20': {applicationVersions: [{applicationVersion: 21}]},
  };
  const {request, calls} = fakeService(key => pages[key] ? ok(pages[key]) : fail(404, {message: key}));
  const c = new Controller(request, 'us-east-1', () => {});
  await c.selectApp('a1');
  assert.equal(c.state.versions.hasNext, true);
  await c.loadVersions(1);
  await c.loadVersions(2);
  assert.deepEqual(c.state.versions.items, [{applicationVersion: 21}]);
  assert.equal(c.state.versions.page, 2);
  assert.equal(c.state.versions.hasNext, false);
  assert.deepEqual(c.state.versions.tokens, [undefined, '10', '20']);
  await c.loadVersions(0);
  assert.deepEqual(c.state.versions.items, [{applicationVersion: 1}]);
  assert.deepEqual(calls.map(x => x.path).at(-1), '/applications/a1/versions?maxResults=10');
});

test('a version list that fails keeps the error in the versions section only', async () => {
  const {request} = fakeService(key => key.startsWith('GET /applications/gone') ? fail(404, {message: 'The application gone does not exist in this Region.'}) : ok({applications: []}));
  const c = new Controller(request, 'us-east-1', () => {});
  await c.loadApps();
  await c.selectApp('gone');
  assert.match(c.state.versions.error, /does not exist/);
  assert.equal(c.state.apps.error, null);
  assert.equal(c.state.versions.hasNext, false);
});

test('a version list for an earlier application that resolves last is dropped and its request aborted', async () => {
  const first = deferred();
  const {request, calls} = fakeService(key => key.startsWith('GET /applications/old/') ? first.promise
    : ok({applicationVersions: [{applicationVersion: 7}]}));
  const c = new Controller(request, 'us-east-1', () => {});
  const stale = c.selectApp('old');
  await flush();
  await c.selectApp('new');
  first.resolve(ok({applicationVersions: [{applicationVersion: 1}]}));
  await stale;
  assert.equal(c.state.appId, 'new');
  assert.deepEqual(c.state.versions.items, [{applicationVersion: 7}]);
  assert.equal(calls[0].signal.aborted, true);
});

test('a failure for an earlier application that resolves last does not replace the current list', async () => {
  const first = deferred();
  const {request} = fakeService(key => key.startsWith('GET /applications/old/') ? first.promise : ok({applicationVersions: [{applicationVersion: 2}]}));
  const c = new Controller(request, 'us-east-1', () => {});
  const stale = c.selectApp('old');
  await flush();
  await c.selectApp('new');
  first.resolve(fail(500, {message: 'late failure'}));
  await stale;
  assert.equal(c.state.versions.error, null);
  assert.deepEqual(c.state.versions.items, [{applicationVersion: 2}]);
});

test('a definition read for an earlier version or application that resolves last is dropped', async () => {
  const slow = deferred();
  const {request, calls} = fakeService(key => key === 'GET /applications/a1/versions/1' ? slow.promise
    : key === 'GET /applications/a1/versions/2' ? ok({applicationVersion: 2, definitionContent: '{"v":2}'})
      : ok({applicationVersions: [{applicationVersion: 1}, {applicationVersion: 2}]}));
  const c = new Controller(request, 'us-east-1', () => {});
  await c.selectApp('a1');
  const stale = c.selectVersion(1);
  await flush();
  await c.selectVersion(2);
  slow.resolve(ok({applicationVersion: 1, definitionContent: '{"v":1}'}));
  await stale;
  assert.equal(c.state.version, 2);
  assert.equal(c.state.detail.value.definitionContent, '{"v":2}');
  assert.equal(calls.find(x => x.path.endsWith('/versions/1')).signal.aborted, true);

  const late = deferred();
  const other = fakeService(key => key === 'GET /applications/a1/versions/1' ? late.promise : ok({applicationVersions: []}));
  const d = new Controller(other.request, 'us-east-1', () => {});
  await d.selectApp('a1');
  const pending = d.selectVersion(1);
  await flush();
  await d.selectApp('b2');
  late.resolve(ok({applicationVersion: 1, definitionContent: '{"v":1}'}));
  await pending;
  assert.equal(d.state.appId, 'b2');
  assert.equal(other.calls.find(x => x.path.endsWith('/versions/1')).signal.aborted, true);
  assert.equal(d.state.detail.value, null);
  assert.equal(d.state.version, 0);
});

test('a failed definition read reports in the detail section and clearing the selection loads nothing', async () => {
  const {request, calls} = fakeService(key => key.endsWith('/versions/3') ? fail(404, {message: 'Version 3 of application a1 was created by an earlier simulator release, which did not keep its definition.'})
    : ok({applicationVersions: []}));
  const c = new Controller(request, 'us-east-1', () => {});
  await c.selectApp('a1');
  await c.selectVersion(3);
  assert.match(c.state.detail.error, /earlier simulator release/);
  assert.equal(c.state.versions.error, null);
  const before = calls.length;
  await c.selectVersion(0);
  assert.equal(calls.length, before);
  assert.deepEqual(c.state.detail, {value: null, error: null, loading: false});
  await c.selectApp('');
  assert.equal(calls.length, before);
  await c.loadVersions(0);
  assert.equal(calls.length, before);
  c.dispose();
});
