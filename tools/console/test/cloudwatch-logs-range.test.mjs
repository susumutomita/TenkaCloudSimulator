import assert from 'node:assert/strict';
import {test} from 'node:test';
import {logRangeUnits, logTimeBounds, logTimeProblem, relativeLogRanges} from '../src/cloudwatch-logs-range.mjs';

const now = Date.UTC(2026, 11, 23, 3, 0, 0), absolute = (startDate, endDate) => ({type: 'absolute', startDate, endDate});
test('a log range becomes the bounds of GetLogEvents', () => {
  assert.deepEqual(logTimeBounds(null, now), {});
  assert.deepEqual(relativeLogRanges.map(range => (now - logTimeBounds(range, now).startTime) / 60000), [5, 30, 60, 720, 1440, 10080]);
  assert.ok(relativeLogRanges.every(range => logRangeUnits.includes(range.unit)));
  // The API leaves out endTime itself. The last selected second is included.
  assert.deepEqual(logTimeBounds(absolute('2026-12-23T02:00:00+00:00', '2026-12-23T02:00:00+00:00')),
    {startTime: now - 3600000, endTime: now - 3600000 + 1000});
  assert.deepEqual(logTimeBounds({type: 'relative', amount: 5000, unit: 'week'}, now), {startTime: 0});
});
test('a log range that the API refuses is not sent', () => {
  for (const range of relativeLogRanges) assert.equal(logTimeProblem(range), '');
  for (const amount of [0, -1, 1.5, NaN, 2 ** 53]) assert.equal(logTimeProblem({type: 'relative', amount, unit: 'hour'}), 'amount');
  assert.equal(logTimeProblem({type: 'relative', amount: 1, unit: 'month'}), 'amount');
  assert.equal(logTimeProblem(absolute('2026-12-23T02:00:00+00:00', '2026-12-23T02:00:00+00:00')), '');
  assert.equal(logTimeProblem(absolute('2026-12-23T02:00:01+00:00', '2026-12-23T02:00:00+00:00')), 'order');
  assert.equal(logTimeProblem(null), 'choose');
  for (const range of [absolute('', ''), absolute('2026-12-23T02:00:00+00:00', '')]) assert.equal(logTimeProblem(range), 'dates');
  assert.equal(logTimeProblem(absolute('1970-01-01T00:00:00+00:00', '2026-12-23T02:00:00+00:00')), '');
  assert.equal(logTimeProblem(absolute('1969-12-31T23:59:59+00:00', '2026-12-23T02:00:00+00:00')), 'epoch');
});
