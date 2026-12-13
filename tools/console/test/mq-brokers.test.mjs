import assert from 'node:assert/strict';
import test from 'node:test';
import {selectWhenIdle} from '../src/idle-selection.mjs';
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

test('the selection stays while a broker detail loads, so no detail is shown under another broker', async () => {
  // The panel as far as its selection goes: the one-at-a-time runner of
  // mq-brokers.jsx, a DescribeBroker that answers when the test lets it and
  // the table's selection handler.
  const active = {current: null};
  const screen = {chosen: [], detail: null};
  const shown = [], waiting = new Map();
  const show = change => {Object.assign(screen, change); shown.push({id: screen.chosen[0]?.id, detail: screen.detail});};
  async function run(work) {
    if (active.current) return;
    const mine = active.current = {};
    try {await work();} finally {if (active.current === mine) active.current = null;}
  }
  const describe = async id => {
    await new Promise(answer => waiting.set(id, answer));
    show({detail: {brokerId: id, brokerArn: 'arn:aws:mq:us-east-1:000000000000:broker:' + id}});
  };
  const select = items => selectWhenIdle(active, items, next => show({chosen: next, detail: null}), item => run(() => describe(item.id)));
  const answer = async id => {waiting.get(id)(); waiting.delete(id); await new Promise(setImmediate);};
  const a = {id: 'b-a'}, b = {id: 'b-b'};
  assert.equal(select([a]), true);
  // B is clicked before A's detail has answered: the selection does not move.
  assert.equal(select([b]), false);
  assert.deepEqual(screen, {chosen: [a], detail: null});
  assert.deepEqual([...waiting.keys()], ['b-a']);
  await answer('b-a');
  assert.equal(screen.detail.brokerId, 'b-a');
  assert.deepEqual(screen.chosen, [a]);
  // Once the load has ended the selection moves and B gets its own detail.
  assert.equal(select([b]), true);
  assert.deepEqual(screen, {chosen: [b], detail: null});
  await answer('b-b');
  assert.equal(screen.detail.brokerId, 'b-b');
  for (const state of shown) assert.ok(state.detail === null || state.detail.brokerId === state.id, JSON.stringify(state));
  assert.equal(select([]), true);
  assert.deepEqual(screen, {chosen: [], detail: null});
  assert.equal(waiting.size, 0);
});
