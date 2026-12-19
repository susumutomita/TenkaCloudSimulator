import assert from 'node:assert/strict';
import test from 'node:test';
import {find, loadPanel, text} from './panel-harness.mjs';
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

test('the MQ panel keeps its selection while a broker detail loads, so no detail is shown under another broker', async () => {
  // A broker list and a DescribeBroker that answers when the test releases it.
  const held = new Map(), described = [];
  const answer = body => ({ok: true, status: 200, text: async () => JSON.stringify(body)});
  const request = async (path, options) => {
    assert.equal(options.method, 'GET');
    if (path.startsWith('/v1/brokers?')) return answer({brokerSummaries: ['b-a', 'b-b'].map(id => ({brokerId: id, brokerName: id, brokerState: 'RUNNING'}))});
    const id = decodeURIComponent(path.slice('/v1/brokers/'.length));
    described.push(id);
    await new Promise(release => held.set(id, release));
    return answer({brokerId: id, brokerArn: 'arn:aws:mq:us-east-1:000000000000:broker:' + id});
  };
  const panel = (await loadPanel('src/mq-brokers.jsx'))({region: 'us-east-1', request, onPending: () => {}});
  panel.render();
  await panel.settle();
  let tree = panel.render();
  const table = () => find(tree, 'table')[0];
  const shown = () => find(tree, 'box').map(text).filter(line => line.startsWith('arn:'));
  const choose = items => {table().props.onSelectionChange({detail: {selectedItems: items}}); tree = panel.render();};
  const release = async id => {held.get(id)(); held.delete(id); await panel.settle(); tree = panel.render();};
  const [a, b] = table().props.items;
  assert.deepEqual([a.id, b.id], ['b-a', 'b-b']);
  assert.equal(table().props.isItemDisabled(b), false);
  choose([a]);
  // While A's detail loads the rows are disabled, and a click on B that
  // reaches the table anyway neither moves the selection nor starts a load.
  assert.equal(table().props.isItemDisabled(b), true);
  choose([b]);
  assert.deepEqual(table().props.selectedItems, [a]);
  assert.deepEqual(described, ['b-a']);
  await release('b-a');
  assert.deepEqual(table().props.selectedItems, [a]);
  assert.deepEqual(shown(), ['arn:aws:mq:us-east-1:000000000000:broker:b-a']);
  assert.equal(table().props.isItemDisabled(b), false);
  // Once the load has ended the selection moves and B gets its own detail.
  choose([b]);
  assert.deepEqual(table().props.selectedItems, [b]);
  assert.deepEqual(shown(), []);
  await release('b-b');
  assert.deepEqual(shown(), ['arn:aws:mq:us-east-1:000000000000:broker:b-b']);
  choose([]);
  assert.deepEqual(table().props.selectedItems, []);
  assert.deepEqual(shown(), []);
  assert.deepEqual(described, ['b-a', 'b-b']);
  assert.equal(held.size, 0);
});
