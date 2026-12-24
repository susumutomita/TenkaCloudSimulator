import assert from 'node:assert/strict';
import test from 'node:test';
import {InvalidList} from '../src/emulator-resources.mjs';
import {eventTime, matchingRows, readStack, stackChanges} from '../src/stack-details.mjs';

test('an answer about a stack is complete or refused', async () => {
  const answer = (list, items, more) => ({Service: list, Region: 'eu-west-1', Items: items, Truncated: false, Partial: false, ...more});
  const read = (list, value) => readStack(async () => ({json: async () => { if (value instanceof Error) throw value; return value; }}), list, 'eu-west-1', 'arn');
  const event = {logical: 'Pool', status: 'CREATE_COMPLETE'}, output = {key: 'Site', value: ''};
  assert.deepEqual(await read('stack-events', answer('stack-events', [event], {Truncated: true, Partial: true})), {items: [event], truncated: true, partial: true});
  assert.deepEqual(await read('stack-outputs', answer('stack-outputs', [output])), {items: [output], truncated: false, partial: false});
  for (const [list, value] of [['stack-events', answer('stack-resources', [])], ['stack-events', answer('stack-events', [], {Region: 'us-east-1'})], ['stack-events', answer('stack-events', null)],
    ['stack-events', answer('stack-events', [output])], ['stack-outputs', answer('stack-outputs', [event])], ['stack-events', null], ['stack-events', new SyntaxError('<html>')]]) {
    await assert.rejects(read(list, value), InvalidList);
  }
  await assert.rejects(read('stack-events', new TypeError('cancelled')), TypeError);
});

test('a stack changes until its status is final', () => {
  const states = ['CREATE_IN_PROGRESS', 'ROLLBACK_IN_PROGRESS', 'UPDATE_ROLLBACK_COMPLETE_CLEANUP_IN_PROGRESS', 'INCOMPLETE', 'CREATE_COMPLETE', 'ROLLBACK_COMPLETE', 'DELETE_FAILED', ''];
  assert.deepEqual(states.map(stackChanges), [true, true, true, true, false, false, false, false]);
});

test('the rows of a stack read as an operator expects them', () => {
  assert.match(eventTime('2030-04-05T06:00:07.5+00:00', 'en-US'), /2030.*:00:07 /);
  assert.deepEqual([eventTime('', 'ja-JP'), eventTime('soon', 'ja-JP')], ['—', '—']);
  const rows = [{logical: 'Pool', reason: 'No room'}, {logical: 'Desk', reason: undefined}];
  assert.deepEqual([matchingRows(rows, ' '), matchingRows(rows, ' ROOM '), matchingRows(rows, 'x')], [rows, [rows[0]], []]);
});
