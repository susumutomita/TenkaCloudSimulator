import assert from 'node:assert/strict';
import {test} from 'node:test';
import {collectPages, errorText, frameRows, groupNames, groupsPath, latestOnly, parseBody, profilePath, serviceRequest, storePageToken, timeText, timesPath} from '../src/codeguru-profiler.mjs';

test('an empty or 204 body parses to an empty object and other shapes are refused', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody(' \n'), {});
  assert.deepEqual(parseBody(undefined), {});
  assert.deepEqual(parseBody('{"a":1}'), {a: 1});
  assert.throws(() => parseBody('[1]'));
  assert.throws(() => parseBody('null'));
});

test('a failure reports the service message or the status', () => {
  assert.equal(errorText(400, {message: 'bad'}), 'bad');
  assert.equal(errorText(404, {Message: 'gone'}), 'gone');
  assert.equal(errorText(403, {}), 'HTTP 403');
});

test('requests are routed to CodeGuru Profiler in the chosen Region', () => {
  const {path, options} = serviceRequest('/profilingGroups', 'ap-northeast-1', {Accept: 'application/json'});
  assert.equal(path, '/profilingGroups');
  assert.equal(options.method, 'GET');
  assert.deepEqual(options.headers, {'X-Simulator-Service': 'codeguru-profiler', 'X-Simulator-Region': 'ap-northeast-1', Accept: 'application/json'});
});

test('paths carry only the members that are set, escaped', () => {
  assert.equal(groupsPath(), '/profilingGroups');
  assert.equal(groupsPath('t-1'), '/profilingGroups?nextToken=t-1');
  const from = new Date(Date.UTC(2026, 10, 6, 0, 0, 0)), to = new Date(Date.UTC(2026, 10, 7, 0, 0, 0));
  assert.equal(timesPath('svc', 'PT1H', from, to, 20),
    '/profilingGroups/svc/profileTimes?period=PT1H&startTime=2026-11-06T00%3A00%3A00.000Z&endTime=2026-11-07T00%3A00%3A00.000Z&orderBy=TimestampDescending&maxResults=20');
  assert.match(timesPath('svc', 'PT5M', from, to, 20, 'tok'), /&nextToken=tok$/);
  assert.equal(profilePath('a b', '2026-11-06T12:00:00.000Z', 'PT5M'), '/profilingGroups/a%20b/profile?startTime=2026-11-06T12%3A00%3A00.000Z&period=PT5M');
});

test('every profiling group page is read from a tokenless first request', async () => {
  const sent = [];
  const pages = [{profilingGroupNames: ['a'], nextToken: 'n1'}, {profilingGroupNames: ['b'], nextToken: 'n2'}, {profilingGroupNames: ['c']}];
  const {pages: got, truncated} = await collectPages(async token => {sent.push(token); return pages[sent.length - 1];});
  assert.deepEqual(sent, [undefined, 'n1', 'n2']);
  assert.equal(truncated, false);
  assert.deepEqual(groupNames(got), ['a', 'b', 'c']);
  const bounded = await collectPages(async () => ({profilingGroupNames: ['x'], nextToken: 'again'}), 3);
  assert.equal(bounded.pages.length, 3);
  assert.equal(bounded.truncated, true);
});

test('page tokens keep the first page tokenless and store each token at the next index, also after Next twice', () => {
  let tokens = storePageToken([undefined], 0, 'p1');
  assert.deepEqual(tokens, [undefined, 'p1']);
  tokens = storePageToken(tokens, 1, 'p2');
  assert.deepEqual(tokens, [undefined, 'p1', 'p2']);
  tokens = storePageToken(tokens, 2, undefined);
  assert.deepEqual(tokens, [undefined, 'p1', 'p2']);
  // Going back to page 0 and reading a different answer drops the stale later tokens.
  assert.deepEqual(storePageToken(tokens, 0, 'q1'), [undefined, 'q1']);
  assert.deepEqual(storePageToken(tokens, 0, undefined), [undefined]);
  assert.deepEqual(storePageToken([], 0, 'p1'), [undefined, 'p1']);
});

test('ISO 8601 wire timestamps are shown in UTC and absent ones as a dash', () => {
  assert.equal(timeText('2026-11-06T12:00:00.000Z'), '2026-11-06T12:00:00Z');
  assert.equal(timeText('2026-11-06T12:00:00.345Z'), '2026-11-06T12:00:00.345Z');
  assert.equal(timeText(1793966400), '2026-11-06T12:00:00Z');
  assert.equal(timeText(undefined), '-');
  assert.equal(timeText('soon'), 'soon');
});

test('frame rows sum self and inclusive samples over every count type and sort by inclusive count', () => {
  const graph = {children: {
    main: {counts: {WALL_TIME: 1}, children: {
      work: {children: {io: {counts: {WALL_TIME: 7, RUNNABLE: 1}}}},
      idle: {counts: {WALL_TIME: 2}}}}}};
  const rows = frameRows(graph);
  assert.deepEqual(rows.map(r => [r.path, r.self, r.total]), [
    ['main', 1, 11], ['main > work > io', 8, 8], ['main > work', 0, 8], ['main > idle', 2, 2]]);
  assert.equal(rows[1].frame, 'io');
  assert.equal(frameRows(graph, 2).length, 2);
  assert.deepEqual(frameRows({}), []);
  assert.deepEqual(frameRows(undefined), []);
});

test('a later load aborts the earlier one and its late answer is not live', async () => {
  const loader = latestOnly();
  const first = loader.start();
  const second = loader.start();
  assert.equal(first.signal.aborted, true);
  assert.equal(first.live(), false);
  assert.equal(second.live(), true);
  // The first selection's response resolves after the second one began: it must be dropped.
  const applied = [];
  const answer = (load, value, delay) => new Promise(resolve => setTimeout(() => {if (load.live()) applied.push(value); resolve();}, delay));
  await Promise.all([answer(first, 'group-a', 20), answer(second, 'group-b', 5)]);
  assert.deepEqual(applied, ['group-b']);
  loader.stop();
  assert.equal(second.signal.aborted, true);
  assert.equal(second.live(), false);
  const third = loader.start();
  assert.equal(third.live(), true);
});
