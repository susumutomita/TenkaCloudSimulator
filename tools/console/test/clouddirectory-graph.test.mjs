import assert from 'node:assert/strict';
import test from 'node:test';
import {attributeRows, childPath, childRows, cloudDirectoryCall, cloudDirectoryPanel, cloudDirectoryRoutes, collectPages, directoryRows, errorMessage, formatTime, latestOnly, parentPath, readBody, valueText} from '../src/clouddirectory-graph.mjs';

function fake(answer) {
  const calls = [];
  const request = async (path, init) => {
    calls.push({path, init, body: JSON.parse(init.body)});
    const reply = await answer(path, init);
    return {ok: (reply.status ?? 200) < 400, status: reply.status ?? 200, text: async () => reply.text ?? JSON.stringify(reply.body ?? {})};
  };
  return {request, calls};
}

function deferred() {
  let resolve;
  const promise = new Promise(yes => { resolve = yes; });
  return {promise, resolve};
}

test('the panel needs the model and every operation it calls', () => {
  const service = {model: 'clouddirectory', operations: [...Object.keys(cloudDirectoryRoutes), 'CreateSchema']};
  assert.equal(cloudDirectoryPanel(service), true);
  for (const operation of Object.keys(cloudDirectoryRoutes)) {
    assert.equal(cloudDirectoryPanel({...service, operations: service.operations.filter(name => name !== operation)}), false, operation);
  }
  assert.equal(cloudDirectoryPanel({...service, model: 'ds'}), false);
  assert.equal(cloudDirectoryPanel(undefined), false);
});

test('a call uses the official route and moves the directory ARN into x-amz-data-partition', async () => {
  const {request, calls} = fake(() => ({body: {Children: {a: 'id'}}}));
  const signal = new AbortController().signal;
  const out = await cloudDirectoryCall(request, 'ap-northeast-1', 'ListObjectChildren', {DirectoryArn: 'arn:d', ObjectReference: {Selector: '/'}}, signal);
  assert.deepEqual(out, {Children: {a: 'id'}});
  assert.equal(calls[0].path, '/amazonclouddirectory/2017-01-11/object/children');
  assert.equal(calls[0].init.method, 'POST');
  assert.equal(calls[0].init.signal, signal);
  assert.equal(calls[0].init.headers['x-amz-data-partition'], 'arn:d');
  assert.equal(calls[0].init.headers['X-Simulator-Service'], 'clouddirectory');
  assert.equal(calls[0].init.headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.deepEqual(calls[0].body, {ObjectReference: {Selector: '/'}});
  // CreateDirectory sends the published schema ARN as the partition.
  await cloudDirectoryCall(request, 'us-east-1', 'CreateDirectory', {SchemaArn: 'arn:s', Name: 'n'});
  assert.equal(calls[1].init.method, 'PUT');
  assert.equal(calls[1].init.headers['x-amz-data-partition'], 'arn:s');
  assert.deepEqual(calls[1].body, {Name: 'n'});
  // ListDirectories has no partition.
  await cloudDirectoryCall(request, 'us-east-1', 'ListDirectories', {});
  assert.equal('x-amz-data-partition' in calls[2].init.headers, false);
});

test('an empty answer, including HTTP 204, is an empty object; errors carry the message or the status', async () => {
  assert.deepEqual(readBody(''), {});
  assert.deepEqual(readBody(undefined), {});
  assert.deepEqual(readBody('[1]'), {unreadable: true});
  assert.deepEqual(readBody('<html>'), {unreadable: true});
  assert.equal(errorMessage(400, {Message: 'No.'}), 'No.');
  assert.equal(errorMessage(502, {unreadable: true}), 'HTTP 502');
  const empty = fake(() => ({status: 204, text: ''}));
  assert.deepEqual(await cloudDirectoryCall(empty.request, 'us-east-1', 'EnableDirectory', {DirectoryArn: 'arn:d'}), {});
  const refused = fake(() => ({status: 400, body: {Message: 'Directory is disabled.'}}));
  await assert.rejects(cloudDirectoryCall(refused.request, 'us-east-1', 'ListObjectChildren', {DirectoryArn: 'arn:d'}), /Directory is disabled\./);
  const html = fake(() => ({status: 200, text: '<html>'}));
  await assert.rejects(cloudDirectoryCall(html.request, 'us-east-1', 'ListDirectories', {}), /HTTP 200/);
});

test('a list follows NextToken twice and more, the first request carries none, and map pages merge', async () => {
  const pages = {first: {Directories: [{Name: 'a'}], NextToken: 't1'}, t1: {Directories: [{Name: 'b'}], NextToken: 't2'}, t2: {Directories: [{Name: 'c'}]}};
  const seen = [];
  const list = await collectPages(async token => { seen.push(token); return pages[token ?? 'first']; }, r => r.Directories);
  assert.deepEqual(seen, [undefined, 't1', 't2']);
  assert.deepEqual(list, {items: [{Name: 'a'}, {Name: 'b'}, {Name: 'c'}], truncated: false});
  const maps = {first: {Children: {a: '1'}, NextToken: 'x'}, x: {Children: {b: '2'}}};
  assert.deepEqual(await collectPages(async token => maps[token ?? 'first'], r => r.Children), {items: {a: '1', b: '2'}, truncated: false});
  const endless = await collectPages(async () => ({SchemaArns: ['s'], NextToken: 'again'}), r => r.SchemaArns);
  assert.equal(endless.truncated, true);
});

test('rows, paths and values are rendered from the documented members', () => {
  assert.deepEqual(directoryRows([{Name: 'b', DirectoryArn: 'arn:2', State: 'DISABLED', CreationDateTime: 1}, {Name: 'a', DirectoryArn: 'arn:1', State: 'ENABLED', CreationDateTime: 2}]),
    [{arn: 'arn:1', name: 'a', state: 'ENABLED', created: 2}, {arn: 'arn:2', name: 'b', state: 'DISABLED', created: 1}]);
  assert.deepEqual(childRows({z: '1', a: '2'}), [{link: 'a', id: '2'}, {link: 'z', id: '1'}]);
  assert.deepEqual(childRows(undefined), []);
  assert.equal(childPath('/', 'hq'), '/hq');
  assert.equal(childPath('/hq', 'eng'), '/hq/eng');
  assert.equal(parentPath('/hq/eng'), '/hq');
  assert.equal(parentPath('/hq'), '/');
  assert.equal(parentPath('/'), '/');
  assert.equal(valueText({StringValue: 's'}), 's');
  assert.equal(valueText({NumberValue: '1.5'}), '1.5');
  assert.equal(valueText({BooleanValue: false}), 'false');
  assert.equal(valueText({DatetimeValue: 1741064767.89}), '2025-03-04T05:06:07.890Z');
  assert.equal(valueText({BinaryValue: 'AAEC'}), 'base64:AAEC');
  assert.equal(valueText(undefined), '');
  assert.equal(formatTime(0), '1970-01-01T00:00:00.000Z');
  assert.deepEqual(attributeRows([{Key: {SchemaArn: 's', FacetName: 'user', Name: 'email'}, Value: {StringValue: 'a@example.com'}}]),
    [{key: 'user.email', facet: 'user', name: 'email', value: 'a@example.com'}]);
});

test('a load for an earlier selection that answers last is aborted and not shown', async () => {
  const loads = latestOnly();
  const shown = [];
  const answers = {first: deferred(), second: deferred()};
  async function select(name) {
    const load = loads.start();
    const value = await answers[name].promise;
    if (load.current()) shown.push(value);
    return load;
  }
  const first = select('first');
  const second = select('second');
  answers.second.resolve('second');
  await second;
  answers.first.resolve('first');
  const old = await first;
  assert.deepEqual(shown, ['second']);
  assert.equal(old.signal.aborted, true);
  loads.stop();
});
