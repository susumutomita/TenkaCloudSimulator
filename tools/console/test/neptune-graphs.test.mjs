import test from 'node:test';
import assert from 'node:assert/strict';
import {cellText, collectPages, fetchPage, formatTime, graphBody, headers, latestOnly, listPath, nextPage, parseBody, resultColumns, runQuery, send, validMemory, validName} from '../src/neptune-graphs.mjs';

// fake records requests and answers them from a queue of [status, text] pairs.
function fake(...answers) {
  const calls = [];
  const request = async (path, init) => {
    calls.push({path, ...init});
    const [status, text] = answers.shift();
    return {ok: status >= 200 && status < 300, status, text: async () => text};
  };
  return {request, calls};
}

test('requests are routed to neptune-graph in the chosen Region and carry the graph for data operations', () => {
  assert.deepEqual(headers('ap-northeast-1'), {'Content-Type': 'application/json', 'X-Simulator-Service': 'neptune-graph', 'X-Simulator-Region': 'ap-northeast-1'});
  assert.equal(headers('us-east-1', 'g-0123456789').graphIdentifier, 'g-0123456789');
});

test('an empty body, including a 204 answer, is an empty object', async () => {
  assert.deepEqual([parseBody(''), parseBody(' \n'), parseBody(undefined), parseBody('{"a":1}')], [{}, {}, {}, {a: 1}]);
  const {request} = fake([204, '']);
  assert.deepEqual(await send(request, 'us-east-1', '/tags/x', 'DELETE'), {});
});

test('a refusal becomes an error with its message and reason', async () => {
  const {request} = fake([400, '{"message":"bad query","reason":"MALFORMED_QUERY"}'], [500, '']);
  await assert.rejects(send(request, 'us-east-1', '/queries', 'POST', {}), /bad query \(MALFORMED_QUERY\)/);
  await assert.rejects(send(request, 'us-east-1', '/graphs', 'GET'), /HTTP 500/);
});

test('paging keeps the first page tokenless and stores each nextToken at the next index; Next twice reaches page 2', async () => {
  assert.equal(listPath('/graphs', ''), '/graphs');
  assert.equal(listPath('/snapshots', 'a/b', {graphIdentifier: 'g-1'}), '/snapshots?graphIdentifier=g-1&nextToken=a%2Fb');
  const {request, calls} = fake([200, '{"graphs":[{"id":"g-1"}],"nextToken":"t1"}'], [200, '{"graphs":[{"id":"g-2"}],"nextToken":"t2"}'], [200, '{"graphs":[{"id":"g-3"}]}']);
  let tokens = [''];
  const first = await fetchPage(request, 'us-east-1', '/graphs', 'graphs', tokens[0], {});
  tokens = nextPage(tokens, 0, first.next);
  const second = await fetchPage(request, 'us-east-1', '/graphs', 'graphs', tokens[1], {});
  tokens = nextPage(tokens, 1, second.next);
  const third = await fetchPage(request, 'us-east-1', '/graphs', 'graphs', tokens[2], {});
  tokens = nextPage(tokens, 2, third.next);
  assert.deepEqual(calls.map(c => c.path), ['/graphs', '/graphs?nextToken=t1', '/graphs?nextToken=t2']);
  assert.deepEqual(tokens, ['', 't1', 't2']);
  assert.deepEqual([first.items, third.items, third.next], [[{id: 'g-1'}], [{id: 'g-3'}], '']);
  // Going back keeps the tokens up to that page.
  assert.deepEqual(nextPage(tokens, 0, 't1'), ['', 't1']);
});

test('collecting pages follows every token and reports a list it stopped early', async () => {
  const seen = [];
  const pages = {'': {items: [1], next: 'a'}, a: {items: [2], next: ''}};
  assert.deepEqual(await collectPages(async token => {seen.push(token); return pages[token];}), {items: [1, 2], truncated: false});
  assert.deepEqual(seen, ['', 'a']);
  let n = 0;
  const endless = await collectPages(async () => ({items: [++n], next: 'more'}));
  assert.equal(endless.truncated, true);
  assert.equal(endless.items.length, 50);
});

test('names and memory follow the documented rules', () => {
  for (const good of ['a', 'social-graph', 'a1-b2', 'x'.repeat(63)]) assert.equal(validName(good, 'g-'), true, good);
  for (const bad of ['', 'G', '1a', 'a-', 'a--b', 'a_b', 'g-x', 'x'.repeat(64)]) assert.equal(validName(bad, 'g-'), false, bad);
  assert.equal(validName('gs-x', 'gs-'), false);
  assert.equal(validName('g-x', 'gs-'), true);
  for (const good of ['16', ' 128 ', '24576']) assert.equal(validMemory(good), true, good);
  for (const bad of ['', '15', '24577', '1.5', '-16', 'abc']) assert.equal(validMemory(bad), false, bad);
  assert.deepEqual(graphBody({name: ' social ', memory: '32', protection: false}), {graphName: 'social', provisionedMemory: 32, deletionProtection: false});
});

test('a query posts openCypher with the graph identifier and returns the result rows', async () => {
  const {request, calls} = fake([200, '{"results":[{"n":1},{"m":{"~id":"x"}}]}'], [200, '{}']);
  const rows = await runQuery(request, 'us-east-1', 'g-0123456789', 'MATCH (n) RETURN n');
  assert.equal(calls[0].path, '/queries');
  assert.equal(calls[0].method, 'POST');
  assert.equal(calls[0].headers.graphIdentifier, 'g-0123456789');
  assert.deepEqual(JSON.parse(calls[0].body), {query: 'MATCH (n) RETURN n', language: 'OPEN_CYPHER'});
  assert.deepEqual(resultColumns(rows), ['n', 'm']);
  assert.deepEqual([cellText(rows[0].n), cellText(rows[1].m), cellText(null), cellText(undefined)], ['1', '{"~id":"x"}', 'null', '']);
  assert.deepEqual(await runQuery(request, 'us-east-1', 'g-0123456789', 'MATCH (n) RETURN n'), []);
  assert.equal(formatTime(1793966400.123), '2026-11-06T12:00:00.123Z');
  assert.equal(formatTime(undefined), '');
});

test('choosing another graph aborts the earlier load, whose late answer publishes nothing', async () => {
  const guard = latestOnly();
  const shown = [];
  let release;
  const slow = new Promise(resolve => {release = resolve;});
  const first = guard.start();
  const firstLoad = slow.then(value => {if (first.current()) shown.push(value);});
  const second = guard.start();
  assert.equal(first.signal.aborted, true);
  if (second.current()) shown.push('g-2 detail');
  release('g-1 detail');
  await firstLoad;
  assert.deepEqual(shown, ['g-2 detail']);
  // Clearing the choice also silences the latest load.
  const third = guard.start();
  guard.cancel();
  assert.equal(third.current(), false);
  assert.equal(third.signal.aborted, true);
});
