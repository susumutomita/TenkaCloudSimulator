import assert from 'node:assert/strict';
import test from 'node:test';
import {brokerRows, canChange, errorText, parseBody, pendingSummary, stateType} from '../src/mq-brokers.mjs';

test('an empty or 204 body parses to an empty object and a non-object body is refused', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody('  \n'), {});
  assert.deepEqual(parseBody(undefined), {});
  assert.deepEqual(parseBody('{"a":1}'), {a: 1});
  assert.throws(() => parseBody('[]'), /Unexpected/);
  assert.throws(() => parseBody('null'), /Unexpected/);
});

test('error text prefers the service message and falls back to the status', () => {
  assert.equal(errorText(409, {Message: 'busy'}), 'busy');
  assert.equal(errorText(400, {message: 'bad'}), 'bad');
  assert.equal(errorText(500, {}), 'HTTP 500');
});

test('only a RUNNING broker can be changed and states map to indicators', () => {
  assert.equal(canChange('RUNNING'), true);
  for (const state of ['CREATION_IN_PROGRESS', 'REBOOT_IN_PROGRESS', 'DELETION_IN_PROGRESS', '', undefined]) assert.equal(canChange(state), false);
  assert.equal(stateType('RUNNING'), 'success');
  assert.equal(stateType('CREATION_FAILED'), 'error');
  assert.equal(stateType('REBOOT_IN_PROGRESS'), 'in-progress');
  assert.equal(stateType(''), 'pending');
});

test('broker rows come from every page and ignore malformed pages', () => {
  const rows = brokerRows([
    {brokerSummaries: [{brokerId: 'b-1', brokerName: 'one', brokerState: 'RUNNING', engineType: 'ACTIVEMQ', deploymentMode: 'SINGLE_INSTANCE', hostInstanceType: 'mq.t3.micro'}]},
    {brokerSummaries: [{brokerId: 'b-2', brokerName: 'two'}]}, {}, {brokerSummaries: 'x'}]);
  assert.deepEqual(rows.map(r => r.id), ['b-1', 'b-2']);
  assert.equal(rows[0].instance, 'mq.t3.micro');
});

test('pending values are summarized for the operator', () => {
  assert.equal(pendingSummary({}), '');
  assert.equal(pendingSummary({pendingEngineVersion: '5.18.0', pendingHostInstanceType: 'mq.m5.large', pendingSecurityGroups: ['sg-1', 'sg-2'], configurations: {pending: {id: 'c', revision: 3}}}),
    'engine 5.18.0; instance mq.m5.large; security groups sg-1,sg-2; configuration revision 3');
});
