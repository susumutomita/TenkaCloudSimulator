import assert from 'node:assert/strict';
import test from 'node:test';
import {SelectionLoads, cleanRoomsOperations, fetchAll, fetchPage, headers, listPath, nextPage, outcome, parseBody, queryBody, send}
  from '../src/cleanrooms-queries.mjs';

const reply = (status, body) => ({ok: status < 400, status, text: async () => body === undefined ? '' : JSON.stringify(body)});

test('an empty response body parses to an empty object', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody('{"a":1}'), {a: 1});
});

test('list paths carry the token and the first page carries none', () => {
  assert.equal(listPath('/memberships', ''), '/memberships');
  assert.equal(listPath('/memberships', 'abc'), '/memberships?nextToken=abc');
  assert.equal(listPath('/memberships', 'abc', {status: 'ACTIVE'}), '/memberships?status=ACTIVE&nextToken=abc');
});

test('Next twice stores each returned token at the following page index', async () => {
  const calls = [];
  const pages = {'': {membershipSummaries: [{id: 'm-1'}], nextToken: 't1'}, t1: {membershipSummaries: [{id: 'm-2'}], nextToken: 't2'}, t2: {membershipSummaries: [{id: 'm-3'}]}};
  const request = async (path, init) => {
    calls.push([path, init.headers['X-Simulator-Service'], init.headers['X-Simulator-Region']]);
    return reply(200, pages[new URL('http://x' + path).searchParams.get('nextToken') || '']);
  };
  let tokens = [''], index = 0;
  const seen = [];
  for (let step = 0; step < 3; step++) {
    const page = await fetchPage(request, 'us-east-1', '/memberships', 'membershipSummaries', tokens[index], {});
    seen.push(...page.items.map(item => item.id));
    tokens = nextPage(tokens, index, page.next);
    if (page.next) index++;
  }
  assert.deepEqual(seen, ['m-1', 'm-2', 'm-3']);
  assert.deepEqual(tokens, ['', 't1', 't2']);
  assert.deepEqual(calls.map(call => call[0]), ['/memberships', '/memberships?nextToken=t1', '/memberships?nextToken=t2']);
  assert.ok(calls.every(call => call[1] === 'cleanrooms' && call[2] === 'us-east-1'));
  assert.deepEqual(nextPage(['', 't1', 't2'], 0, 'u1'), ['', 'u1']);
});

test('fetchAll follows every nextToken so the panel lists what the API lists', async () => {
  const pages = {'': {protectedQueries: [{id: 'q-1'}, {id: 'q-2'}], nextToken: 'n'}, n: {protectedQueries: [{id: 'q-3'}]}};
  const request = async path => reply(200, pages[new URL('http://x' + path).searchParams.get('nextToken') || '']);
  const all = await fetchAll(request, 'us-east-1', '/memberships/m-1/protectedQueries', 'protectedQueries');
  assert.deepEqual(all.map(q => q.id), ['q-1', 'q-2', 'q-3']);
});

test('a failed list reports the service message, not an empty table', async () => {
  const request = async () => reply(400, {message: 'The nextToken is not valid for this request.'});
  await assert.rejects(fetchPage(request, 'us-east-1', '/memberships', 'membershipSummaries', 'x', {}), /nextToken is not valid/);
});

test('a delete that answers 204 with no body succeeds', async () => {
  assert.deepEqual(await send(async () => reply(204), 'us-east-1', '/memberships/m-1', 'DELETE'), {});
  await assert.rejects(send(async () => reply(409, {message: 'creator cannot leave'}), 'us-east-1', '/memberships/m-1', 'DELETE'), /creator cannot leave/);
});

test('a query is started with the official members and its outcome is shown as reported', async () => {
  let sent;
  const request = async (path, init) => {sent = [path, init.method, JSON.parse(init.body)]; return reply(200, {protectedQuery: {status: 'FAILED', error: {code: 'MALFORMED_QUERY', message: 'not allowed'}}});};
  const body = await send(request, 'us-east-1', '/memberships/m-1/protectedQueries', 'POST', queryBody('SELECT SUM(a) FROM t'));
  assert.deepEqual(sent, ['/memberships/m-1/protectedQueries', 'POST', {type: 'SQL', sqlParameters: {queryString: 'SELECT SUM(a) FROM t'}}]);
  assert.equal(outcome(body.protectedQuery), 'MALFORMED_QUERY: not allowed');
  assert.equal(outcome({status: 'SUCCESS', result: {output: {s3: {location: 's3://r/q/result.csv'}}}}), 's3://r/q/result.csv');
  assert.equal(outcome(null), '');
  assert.ok(cleanRoomsOperations.includes('StartProtectedQuery'));
  assert.equal(headers('ap-northeast-1')['X-Simulator-Region'], 'ap-northeast-1');
});

test('a load for an earlier selection that resolves last is dropped and aborted', async () => {
  const loads = new SelectionLoads();
  const shown = [];
  let releaseOld;
  const oldAnswer = new Promise(resolve => {releaseOld = resolve;});
  const load = async (key, answer) => {
    const ticket = loads.begin(key);
    const value = await answer;
    if (loads.current(ticket)) shown.push(value);
    return ticket;
  };
  const first = load('m-1', oldAnswer);
  const second = await load('m-2', Promise.resolve('detail of m-2'));
  releaseOld('detail of m-1');
  const old = await first;
  assert.deepEqual(shown, ['detail of m-2']);
  assert.equal(old.controller.signal.aborted, true);
  assert.equal(loads.current(second), true);
  loads.clear();
  assert.equal(loads.current(second), false);
  assert.equal(second.controller.signal.aborted, true);
});
