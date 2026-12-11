import test from 'node:test';
import assert from 'node:assert/strict';
import {formatTime, groupRows, jobKey, jobPath, jobsPath, listAll, matchRequest, metricRows, parseAttributes, readBody, selectionLoader, validMatch} from '../src/entity-resolution.mjs';

const tick = () => new Promise(resolve => setTimeout(resolve));
const reply = (status, body) => ({ok: status < 400, status, text: async () => body === undefined ? '' : JSON.stringify(body)});

test('attributes are field=value lines and keep everything after the first equals sign', () => {
  assert.deepEqual(parseAttributes('email=a@example.com\n\n phone = 555=0100 \n').attributes, {email: 'a@example.com', phone: ' 555=0100 '});
  assert.deepEqual(parseAttributes('').attributes, {});
});

test('a line without a field name or a repeated field is an error naming the line', () => {
  assert.deepEqual(parseAttributes('email=a\nnoequals'), {error: 'line', line: 2});
  assert.deepEqual(parseAttributes('=x'), {error: 'line', line: 1});
  assert.deepEqual(parseAttributes('a=1\nb=2\na=3'), {error: 'duplicate', line: 3, key: 'a'});
});

test('the request names the workflow in the path and sends one record', () => {
  assert.deepEqual(matchRequest('my flow', 'arn:aws:glue:us-east-1:000000000000:table/d/t', 'r-1', {email: 'a'}), {
    path: '/matchingworkflows/my%20flow/generateMatches',
    body: {records: [{inputSourceARN: 'arn:aws:glue:us-east-1:000000000000:table/d/t', uniqueId: 'r-1', recordAttributeMap: {email: 'a'}}]}});
});

test('a match needs a workflow, a source, a valid unique id and at least one attribute', () => {
  assert.equal(validMatch('w', 's', 'id_1-x', {a: '1'}), true);
  for (const args of [['', 's', 'id', {a: '1'}], ['w', '', 'id', {a: '1'}], ['w', 's', 'bad id', {a: '1'}], ['w', 's', 'x'.repeat(39), {a: '1'}], ['w', 's', 'id', {}], ['w', 's', 'id', undefined]])
    assert.equal(validMatch(...args), false, JSON.stringify(args));
});

test('an empty body reads as an empty object and a body is parsed', async () => {
  assert.deepEqual(await readBody(reply(204)), {});
  assert.deepEqual(await readBody(reply(200, {a: 1})), {a: 1});
});

test('every page of a list is followed through nextToken', async () => {
  const seen = [];
  const pages = {'': {items: [{n: 1}], nextToken: 'a b'}, 'a b': {items: [{n: 2}], nextToken: 'c'}, c: {items: [{n: 3}]}};
  const items = await listAll(async path => {
    seen.push(path);
    const token = new URL(path, 'http://x').searchParams.get('nextToken') || '';
    return reply(200, pages[token]);
  }, '/list?maxResults=1', 'items');
  assert.deepEqual(items, [{n: 1}, {n: 2}, {n: 3}]);
  assert.deepEqual(seen, ['/list?maxResults=1', '/list?maxResults=1&nextToken=a%20b', '/list?maxResults=1&nextToken=c']);
});

test('a list answers with the server message on failure and refuses a list that never ends', async () => {
  await assert.rejects(listAll(async () => reply(403, {message: 'denied'}), '/list', 'items'), /denied/);
  await assert.rejects(listAll(async () => reply(500), '/list', 'items'), /HTTP 500/);
  await assert.rejects(listAll(async () => reply(200, {items: [], nextToken: 't'}), '/list', 'items'), /did not end/);
  assert.deepEqual(await listAll(async () => reply(200, {}), '/list', 'items'), []);
});

test('group rows list each record with the match ID and the rule', () => {
  const rows = groupRows({matchGroups: [{matchId: 'm', matchRule: 'by-email', records: [{inputSourceARN: 's', recordId: 'r1'}, {inputSourceARN: 's', recordId: 'r2'}]}, {matchId: 'n', matchRule: '', records: [{inputSourceARN: 's', recordId: 'r3'}]}]});
  assert.deepEqual(rows.map(r => [r.matchId, r.rule, r.recordId]), [['m', 'by-email', 'r1'], ['m', 'by-email', 'r2'], ['n', '', 'r3']]);
  assert.equal(new Set(rows.map(r => r.key)).size, 3);
  assert.deepEqual(groupRows(null), []);
});

test('a selection drops the answer of an earlier selection that resolves last', async () => {
  const published = [];
  const pending = {};
  const select = selectionLoader((key, signal) => new Promise((resolve, reject) => {
    pending[key] = {resolve, reject};
    if (signal.aborted) published.push({aborted: key});
    else signal.addEventListener('abort', () => published.push({aborted: key}));
  }), state => published.push(state));
  const first = select('people');
  const second = select('orders');
  await tick();
  pending.orders.resolve({name: 'orders'});
  await second;
  pending.people.resolve({name: 'people'});
  await first;
  const finals = published.filter(s => s.data);
  assert.deepEqual(finals, [{key: 'orders', loading: false, data: {name: 'orders'}, error: ''}]);
  assert.ok(published.some(s => s.aborted === 'people'));
  const failing = select('broken');
  await tick();
  pending.broken.reject(new Error('denied'));
  await failing;
  assert.deepEqual(published.at(-1), {key: 'broken', loading: false, data: null, error: 'denied'});
  await select('');
  assert.deepEqual(published.at(-1), {key: '', loading: false, data: null, error: ''});
});

test('a failure of an earlier selection is dropped too', async () => {
  const published = [];
  const pending = {};
  const select = selectionLoader(key => new Promise((resolve, reject) => {pending[key] = {resolve, reject};}), state => published.push(state));
  const first = select('a');
  const second = select('b');
  await tick();
  pending.a.reject(new Error('late failure'));
  await first;
  pending.b.resolve([]);
  await second;
  assert.ok(!published.some(s => s.error === 'late failure'));
  assert.deepEqual(published.at(-1), {key: 'b', loading: false, data: [], error: ''});
});

test('job paths and keys name the workflow, so a job is never shown under another workflow', () => {
  assert.equal(jobsPath('my flow'), '/matchingworkflows/my%20flow/jobs');
  assert.equal(jobKey('people', 'abc'), 'people\nabc');
  assert.equal(jobKey('', 'abc'), '');
  assert.equal(jobKey('people', ''), '');
  assert.equal(jobPath(jobKey('my flow', '0123')), '/matchingworkflows/my%20flow/jobs/0123');
  assert.notEqual(jobKey('people', 'abc'), jobKey('orders', 'abc'));
});

test('jobs list every page and metrics keep the documented order', async () => {
  const pages = {'': {jobs: [{jobId: 'b'}], nextToken: 't1'}, t1: {jobs: [{jobId: 'a'}], nextToken: 't2'}, t2: {jobs: []}};
  const seen = [];
  const jobs = await listAll(async path => {
    seen.push(path);
    return reply(200, pages[new URL(path, 'http://x').searchParams.get('nextToken') || '']);
  }, jobsPath('people') + '?maxResults=25', 'jobs');
  assert.deepEqual(jobs.map(j => j.jobId), ['b', 'a']);
  assert.equal(seen.length, 3);
  assert.ok(!seen[0].includes('nextToken'));
  assert.deepEqual(metricRows({metrics: {matchIDs: 2, inputRecords: 4, recordsNotProcessed: 0}}), [
    {name: 'inputRecords', value: '4'}, {name: 'recordsNotProcessed', value: '0'}, {name: 'matchIDs', value: '2'}]);
  assert.deepEqual(metricRows({}), []);
  assert.equal(formatTime(1793966400.123), '2026-11-06T12:00:00.123Z');
  assert.equal(formatTime(undefined), '');
});
