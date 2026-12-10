import test from 'node:test';
import assert from 'node:assert/strict';
import {clampCount, evaluationPath, scheduleRows, stateNote, validPolicyId} from '../src/dlm-schedules.mjs';

test('policy ids follow the official policy-<17 hex> form', () => {
  assert.equal(validPolicyId(' policy-0123456789abcdef0 '), true);
  for (const bad of ['', 'policy-xyz', 'policy-0123456789ABCDEF0', 'arn:aws:dlm:us-east-1:000000000000:policy/policy-0123456789abcdef0']) assert.equal(validPolicyId(bad), false, bad);
});

test('count is clamped to 1-24 and defaults to 5 when it is not a number', () => {
  assert.deepEqual([clampCount('0'), clampCount(99), clampCount('7.9'), clampCount('x'), clampCount(-3)], [1, 24, 7, 5, 1]);
});

test('the evaluation path encodes region and policy and bounds the count', () => {
  assert.equal(evaluationPath('us-east-1', ' policy-0123456789abcdef0 ', 100),
    '/_simulator/v1/dlm/schedules?region=us-east-1&policy=policy-0123456789abcdef0&count=24');
});

test('every start time is a row, a short list names the search bound and an empty schedule keeps one row', () => {
  const rows = scheduleRows({searchedUntil: '2031-11-10T12:00:00Z', schedules: [
    {index: 0, name: 'daily', kind: 'interval', windowMinutes: 60, occurrences: ['2026-11-06T15:00:00Z', '2026-11-06T21:00:00Z']},
    {index: 1, kind: 'cron', horizonReached: true, occurrences: ['2028-02-29T00:00:00Z']},
    {index: 2, kind: 'cron', horizonReached: true, occurrences: []}]});
  assert.deepEqual(rows.map(r => [r.key, r.at, r.end]), [['0:0', '2026-11-06T15:00:00Z', ''], ['0:1', '2026-11-06T21:00:00Z', ''],
    ['1:0', '2028-02-29T00:00:00Z', ''], ['1:end', '', '2031-11-10T12:00:00Z'], ['2:none', '', '']]);
  assert.deepEqual(rows.map(r => r.window), [60, 60, 0, 0, 0]);
  assert.deepEqual(scheduleRows(null), []);
});

test('the state note says why no run is listed', () => {
  assert.equal(stateNote(null), 'none');
  assert.equal(stateNote({state: 'DISABLED', schedules: []}), 'disabled');
  assert.equal(stateNote({state: 'ENABLED', unsupported: 'x', schedules: []}), 'unsupported');
  assert.equal(stateNote({state: 'ENABLED', schedules: []}), 'empty');
  assert.equal(stateNote({state: 'ENABLED', schedules: [{}]}), 'enabled');
});
