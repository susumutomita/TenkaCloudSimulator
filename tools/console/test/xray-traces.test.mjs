import test from 'node:test';
import assert from 'node:assert/strict';
import {recentWindow, secondsText, segmentRows, summaryQuery, traceRows, windowSeconds} from '../src/xray-traces.mjs';

const trace = '1-6727d1c0-000000000000000000000001';
const segment = (id, members = {}) => ({Id: id, Document: JSON.stringify({id, trace_id: trace, name: 'checkout', start_time: 10, end_time: 11.5, ...members})});

test('query exactly the last six hours and repeat that window with a continuation token', () => {
  const range = recentWindow(Date.UTC(2026, 10, 6, 12, 0, 0, 750));
  assert.deepEqual(range, {StartTime: 1793966400 - windowSeconds, EndTime: 1793966400});
  assert.equal(range.EndTime - range.StartTime, 6 * 3600);
  assert.deepEqual(summaryQuery(range, ''), {...range, TimeRangeType: 'TraceId'});
  assert.deepEqual(summaryQuery(range, 'abc'), {...range, TimeRangeType: 'TraceId', NextToken: 'abc'});
});

test('show only summary members the service returned', () => {
  const {rows, next} = traceRows({NextToken: 'more', TraceSummaries: [
    {Id: trace, StartTime: 1793966340, Duration: 1.5, ResponseTime: 1.5, HasFault: true, HasError: false, HasThrottle: true, IsPartial: false,
      Http: {HttpMethod: 'POST', HttpURL: 'https://shop.test/cart', HttpStatus: 503}},
    {Id: trace.slice(0, -1) + '2', StartTime: 1793966341.25, HasThrottle: false, IsPartial: true},
  ]});
  assert.equal(next, 'more');
  assert.deepEqual(rows[0], {id: trace, started: '2026-11-06T11:59:00.000Z', duration: 1.5, responseTime: 1.5, flags: ['fault', 'throttle'],
    rooted: true, partial: false, method: 'POST', url: 'https://shop.test/cart', status: 503});
  // No root segment is stored: there is no result to report and no duration yet.
  assert.deepEqual(rows[1], {id: trace.slice(0, -1) + '2', started: '2026-11-06T11:59:01.250Z', duration: undefined, responseTime: undefined,
    flags: [], rooted: false, partial: true, method: undefined, url: undefined, status: undefined});
  assert.deepEqual(traceRows({TraceSummaries: []}), {rows: [], next: ''});
});

test('refuse a summaries response that is not the official shape', () => {
  const valid = {Id: trace, StartTime: 1793966340, HasThrottle: false, IsPartial: false};
  for (const data of [null, {}, {TraceSummaries: {}}, {TraceSummaries: [], NextToken: 5},
    {TraceSummaries: [null]}, {TraceSummaries: [{...valid, Id: trace.toUpperCase()}]}, {TraceSummaries: [{...valid, Id: undefined}]},
    {TraceSummaries: [{...valid, StartTime: '1793966340'}]}, {TraceSummaries: [{...valid, Duration: -1}]},
    {TraceSummaries: [{...valid, HasFault: 'true'}]}, {TraceSummaries: [{...valid, Http: []}]},
    {TraceSummaries: [{...valid, Http: {HttpStatus: '503'}}]}, {TraceSummaries: [valid, valid]}]) {
    assert.throws(() => traceRows(data), /Invalid|Duplicate/, JSON.stringify(data));
  }
});

test('list each stored segment once with parents before their children', () => {
  const root = 'aaaaaaaaaaaaaaaa', late = 'bbbbbbbbbbbbbbbb', early = 'cccccccccccccccc', leaf = 'dddddddddddddddd', orphan = 'eeeeeeeeeeeeeeee';
  const rows = segmentRows({Id: trace, Segments: [
    segment(leaf, {parent_id: early, start_time: 10.2, end_time: 10.3, error: true}),
    segment(late, {parent_id: root, start_time: 10.6, end_time: undefined, in_progress: true}),
    segment(orphan, {parent_id: 'ffffffffffffffff', start_time: 9, end_time: 9.5}),
    segment(root, {fault: true, throttle: false}),
    segment(early, {parent_id: root, start_time: 10.1, end_time: 10.4}),
  ]});
  assert.deepEqual(rows.map(row => [row.id, row.depth]), [[orphan, 0], [root, 0], [early, 1], [leaf, 2], [late, 1]]);
  assert.deepEqual(rows[1], {id: root, name: 'checkout', parent: '', started: '1970-01-01T00:00:10.000Z', inProgress: false, duration: 1.5, flags: ['fault'], depth: 0});
  assert.deepEqual(rows[4], {id: late, name: 'checkout', parent: root, started: '1970-01-01T00:00:10.600Z', inProgress: true, duration: undefined, flags: [], depth: 1});
  assert.equal(rows[2].duration, 0.3);
  assert.deepEqual(rows[3].flags, ['error']);
});

test('list segments on a parent cycle instead of looping or dropping them', () => {
  const first = 'aaaaaaaaaaaaaaaa', second = 'bbbbbbbbbbbbbbbb';
  const rows = segmentRows({Segments: [segment(second, {parent_id: first, start_time: 11, end_time: 12}), segment(first, {parent_id: second})]});
  assert.deepEqual(rows.map(row => [row.id, row.depth]), [[first, 0], [second, 1]]);
  assert.deepEqual(segmentRows({Segments: []}), []);
});

test('refuse a trace whose segment documents do not match their identifiers', () => {
  const id = 'aaaaaaaaaaaaaaaa';
  for (const segments of [undefined, [{Id: id, Document: '{'}], [{Id: id}], [{Id: id, Document: 'null'}],
    [{...segment(id), Id: 'bbbbbbbbbbbbbbbb'}], [segment('short')], [segment(id, {name: ''})], [segment(id, {start_time: '10'})],
    [segment(id, {end_time: 9})], [segment(id, {end_time: undefined})], [segment(id, {in_progress: true})],
    [segment(id, {parent_id: 7})], [segment(id), segment(id)]]) {
    assert.throws(() => segmentRows({Segments: segments}), /Invalid|Duplicate/, JSON.stringify(segments));
  }
});

test('format only real durations', () => {
  assert.equal(secondsText(1.5), '1.500 s');
  assert.equal(secondsText(0), '0.000 s');
  assert.equal(secondsText(undefined), '-');
  assert.equal(secondsText(Number.NaN), '-');
});
