import test from 'node:test';
import assert from 'node:assert/strict';
import {deliveriesPath, deliveryRows, deliverySummary} from '../src/event-deliveries.mjs';

const record = (members = {}) => ({sequence: 2, eventBus: 'shop', rule: 'paid', targetId: 'queue', targetArn: 'arn:aws:sqs:us-east-1:000000000000:orders',
  eventId: 'e-1', status: 'DELIVERED', detail: 'SQS message m-1', at: '2026-11-06T12:00:00Z', ...members});

test('read the delivery list of the selected Region from the simulator path', () => {
  assert.equal(deliveriesPath('us-east-1'), '/_simulator/v1/events/us-east-1/deliveries');
  assert.equal(deliveriesPath('a/b'), '/_simulator/v1/events/a%2Fb/deliveries');
});

test('show every recorded attempt and count failures apart from deliveries', () => {
  const rows = deliveryRows({deliveries: [record(), record({sequence: 1, status: 'FAILED', detail: 'AccessDenied'})]});
  assert.equal(rows.length, 2);
  assert.deepEqual(rows[0], {sequence: 2, bus: 'shop', rule: 'paid', targetId: 'queue', targetArn: 'arn:aws:sqs:us-east-1:000000000000:orders',
    eventId: 'e-1', status: 'DELIVERED', detail: 'SQS message m-1', at: '2026-11-06T12:00:00Z'});
  assert.deepEqual(deliverySummary(rows), {delivered: 1, failed: 1});
  assert.deepEqual(deliveryRows({deliveries: []}), []);
});

test('refuse a delivery list that is not the recorded shape', () => {
  for (const data of [null, {}, {deliveries: {}}, {deliveries: [null]}, {deliveries: [record({status: 'PENDING'})]},
    {deliveries: [record({sequence: '1'})]}, {deliveries: [record({detail: undefined})]}, {deliveries: [record({eventId: 5})]}]) {
    assert.throws(() => deliveryRows(data), /Invalid/, JSON.stringify(data));
  }
});
