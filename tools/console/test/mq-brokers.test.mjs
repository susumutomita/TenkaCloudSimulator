import assert from 'node:assert/strict';
import test from 'node:test';
import {find, loadPanel, text} from './panel-harness.mjs';
import {brokerRows, brokerUpdate, canChange, errorText, parseBody, pendingSummary, stateType} from '../src/mq-brokers.mjs';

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

test('UpdateBroker omits unchanged members and validates the effective versions before and after reboot', () => {
  const active = {engineType: 'ACTIVEMQ', engineVersion: '5.17.9', autoMinorVersionUpgrade: true};
  const pending = {...active, pendingEngineVersion: '5.17.10'};
  const rabbit = {engineType: 'RABBITMQ', engineVersion: '3.12', autoMinorVersionUpgrade: false};
  assert.equal(brokerUpdate(active, '5.17.9', true).problem, 'unchanged');
  assert.equal(brokerUpdate(pending, '5.17.10', true).problem, 'unchanged');
  assert.deepEqual(brokerUpdate(pending, '', false).input, {autoMinorVersionUpgrade: false});
  assert.deepEqual(brokerUpdate(active, ' 5.17.10 ', true).input, {engineVersion: '5.17.10'});
  assert.deepEqual(brokerUpdate(pending, '5.17', false).input, {engineVersion: '5.17', autoMinorVersionUpgrade: false});
  for (const target of ['5', '5.18.x', '5.18.0.1', '5.018', '5.17.18446744073709551616', '1234567890123456.1234567890123456']) {
    assert.equal(brokerUpdate(active, target, true).problem, 'version', target);
  }
  for (const target of ['5.17.8', '5.9', '4.23']) assert.equal(brokerUpdate(pending, target, true).problem, 'downgrade');
  assert.equal(brokerUpdate(active, '5.18', false).problem, 'automatic');
  assert.equal(brokerUpdate({...active, pendingEngineVersion: '5.18'}, '', false).problem, 'automatic');
  assert.equal(brokerUpdate({...active, engineVersion: undefined}, '5.17', false).problem, 'automatic');
  assert.deepEqual(brokerUpdate({...active, engineVersion: 'legacy'}, '5.18', true).input, {engineVersion: '5.18'});
  assert.equal(brokerUpdate(rabbit, '3.13', false).problem, 'automatic');
  assert.deepEqual(brokerUpdate(rabbit, '3.13', true).input, {engineVersion: '3.13', autoMinorVersionUpgrade: true});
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

test('broker edits use the regional API, keep denied drafts and read back pending and applied versions', async () => {
  const region = 'us-east-1', path = '/v1/brokers/b-a', list = '/v1/brokers?maxResults=100';
  const original = {brokerId: 'b-a', brokerName: 'orders', brokerState: 'RUNNING', engineType: 'ACTIVEMQ',
    brokerArn: 'arn:aws:mq:us-east-1:000000000000:broker:orders:b-a', engineVersion: '5.17.6', autoMinorVersionUpgrade: false};
  const pending = {...original, pendingEngineVersion: '5.18', autoMinorVersionUpgrade: true};
  const applied = {...original, engineVersion: '5.18', autoMinorVersionUpgrade: true};
  const concurrent = {...applied, pendingEngineVersion: '5.18.1'};
  const page = {brokerSummaries: [original, {...original, brokerId: 'b-b', brokerName: 'other'}]};
  const calls = [], locks = [];
  const answer = (body, status = 200) => ({status, ok: status < 400, text: async () => body ? JSON.stringify(body) : ''});
  let release;
  const replies = [answer(page), answer(original), answer(original), answer({message: 'Update denied'}, 403),
    answer(original), answer({brokerId: 'b-a', engineVersion: '5.18'}), new Promise(resolve => {release = () => resolve(answer(pending));}),
    answer(null, 204), answer({...applied, brokerState: 'REBOOT_IN_PROGRESS'}),
    answer(page), answer(applied), answer(concurrent),
    answer(concurrent), answer({brokerId: 'b-a'}), answer({Message: 'Read denied'}, 403),
    answer({...applied, brokerId: 'b-bad'})];
  const request = async (path, options) => {calls.push({path, ...options}); return replies.shift();};
  const panel = (await loadPanel('src/mq-brokers.jsx'))({region, request, onPending: value => locks.push(value)});
  const get = name => find(panel.render(), name)[0]?.props;
  const choose = index => get('table').onSelectionChange({detail: {selectedItems: [get('table').items[index]]}});
  const button = name => find(panel.render(), 'button').find(node => text(node) === name).props;
  const submit = () => get('space-between').children.find(node => node?.type === 'form').props.onSubmit;
  const event = {preventDefault() {}};
  panel.render();
  await panel.settle();
  choose(0);
  await panel.settle();
  assert.equal(button('Save changes').disabled, true);
  get('input').onChange({detail: {value: '5.18'}});
  assert.equal(button('Save changes').disabled, true);
  assert.match(find(panel.render(), 'form-field')[1].props.errorText, /automatic upgrades/);
  submit()(event);
  assert.equal(calls.length, 2);
  get('checkbox').onChange({detail: {checked: true}});
  assert.equal(button('Reboot broker').disabled, true);
  const save = submit();
  save(event);
  await panel.settle();
  assert.equal(get('alert').children, 'Update denied');
  assert.equal(get('input').value, '5.18');
  assert.equal(get('checkbox').checked, true);
  save(event);
  save(event);
  await panel.settle();
  choose(1);
  assert.equal(get('table').selectedItems[0].id, 'b-a');
  assert.equal(locks.at(-1), true);
  assert.equal(calls.length, 7);
  const update = calls.at(-2);
  assert.deepEqual(update.headers, {'X-Simulator-Service': 'mq', 'X-Simulator-Region': region, 'Content-Type': 'application/json'});
  assert.deepEqual(JSON.parse(update.body), {engineVersion: '5.18', autoMinorVersionUpgrade: true});
  release();
  await panel.settle();
  assert.equal(locks.at(-1), false);
  assert.match(text(panel.render()), /Current engine version: 5\.17\.6Pending until reboot: engine 5\.18/);
  assert.equal(get('input').value, '');
  assert.equal(button('Save changes').disabled, true);
  save(event); // An old submit handler no longer owns this editor.
  button('Reboot broker').onClick();
  await panel.settle();
  assert.equal(get('alert').children, 'Reboot accepted');
  assert.equal(get('table').selectedItems[0].state, 'REBOOT_IN_PROGRESS');
  assert.equal(button('Reboot broker').disabled, true);
  assert.equal(get('input'), undefined);
  assert.match(text(panel.render()), /Current engine version: 5\.18/);
  assert.doesNotMatch(text(panel.render()), /Pending until reboot/);
  button('Refresh').onClick();
  await panel.settle();
  assert.equal(get('table').selectedItems[0].state, 'RUNNING');
  get('input').onChange({detail: {value: '5.19'}});
  submit()(event);
  await panel.settle();
  assert.match(get('alert').children, /Broker settings changed/);
  assert.match(text(panel.render()), /Pending until reboot: engine 5\.18\.1/);
  assert.equal(button('Save changes').disabled, true);
  get('input').onChange({detail: {value: '5.19'}});
  submit()(event);
  await panel.settle();
  assert.equal(get('alert').type, 'error');
  assert.match(get('alert').children, /accepted.*Refresh failed.*Read denied/);
  assert.equal(get('input'), undefined);
  assert.equal(button('Reboot broker').disabled, true);
  choose(1);
  await panel.settle();
  assert.match(get('alert').children, /do not match/);
  assert.equal(get('input'), undefined);
  assert.equal(locks.at(-1), false);
  assert.deepEqual(calls.map(c => [c.method, c.path]), [
    ['GET', list], ['GET', path], ['GET', path], ['PUT', path], ['GET', path], ['PUT', path], ['GET', path],
    ['POST', path + '/reboot'], ['GET', path], ['GET', list], ['GET', path],
    ['GET', path], ['GET', path], ['PUT', path], ['GET', path], ['GET', '/v1/brokers/b-b']
  ]);
  assert.equal(calls.find(call => call.method === 'POST').body, undefined);
  assert.deepEqual(JSON.parse(calls.at(-3).body), {engineVersion: '5.19'});
});
