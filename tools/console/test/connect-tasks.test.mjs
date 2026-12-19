import assert from 'node:assert/strict';
import test from 'node:test';
import {ConnectTasksView, connectCall, connectOperations, connectPages, connectPanel, errorMessage, formatTime, parseAttributes, readBody, sampleFlow} from '../src/connect-tasks.mjs';

// A fake request whose answers the test releases one by one, in any order.
function deferred() {
  const pending = [];
  const request = (path, init) => new Promise((resolve, reject) => {
    init.signal?.addEventListener('abort', () => reject(Object.assign(Error('aborted'), {name: 'AbortError'})));
    pending.push({path, method: init.method, input: init.body === undefined ? undefined : JSON.parse(init.body), headers: init.headers,
      answer: (body, status = 200) => resolve({ok: status < 400, status, text: async () => typeof body === 'string' ? body : JSON.stringify(body)})});
  });
  return {request, pending};
}

const tick = () => new Promise(resolve => setTimeout(resolve, 0));

test('the panel needs the connect model and every operation it calls', () => {
  const service = {model: 'connect', operations: [...connectOperations, 'GetContactAttributes']};
  assert.equal(connectPanel(service), true);
  for (const operation of connectOperations) assert.equal(connectPanel({...service, operations: service.operations.filter(name => name !== operation)}), false, operation);
  assert.equal(connectPanel({...service, model: 'connectcases'}), false);
  assert.equal(connectPanel(undefined), false);
});

test('attributes follow the documented key rule and the sample flow is Flow language', () => {
  assert.deepEqual(parseAttributes('tier=gold\nnote-1= a=b\nflag'), {tier: 'gold', 'note-1': ' a=b', flag: ''});
  for (const bad of ['a b=1', 'k.x=1', '=v']) assert.throws(() => parseAttributes(bad), /Attribute keys/, bad);
  const flow = JSON.parse(sampleFlow);
  assert.equal(flow.Version, '2019-10-30');
  assert.ok(flow.Actions.some(action => action.Identifier === flow.StartAction));
  assert.equal(formatTime(1793966400.123), '2026-11-06T12:00:00.123Z');
  assert.equal(formatTime(undefined), '-');
});

test('a refusal shows its message and flow problems; an empty body is an empty answer', async () => {
  assert.deepEqual(readBody(''), {});
  assert.deepEqual(readBody('[1]'), {unreadable: true});
  assert.equal(errorMessage(400, {message: 'The flow is not valid.', problems: [{message: 'Version must be 2019-10-30.'}]}), 'The flow is not valid. Version must be 2019-10-30.');
  assert.equal(errorMessage(410, {Message: 'gone'}), 'gone');
  assert.equal(errorMessage(502, readBody('<html>')), 'HTTP 502');
  const {request, pending} = deferred();
  const call = connectCall(request, 'ap-northeast-1', 'POST', '/contact/stop', {InstanceId: 'i', ContactId: 'c'});
  pending[0].answer('', 200);
  assert.deepEqual(await call, {});
  assert.equal(pending[0].headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.equal(pending[0].headers['X-Simulator-Service'], 'connect');
});

test('lists follow every NextToken and the first page has none', async () => {
  const {request, pending} = deferred();
  const listed = connectPages(request, 'us-east-1', '/contact-flows-summary/i', 'ContactFlowSummaryList');
  await tick();
  assert.equal(pending[0].path, '/contact-flows-summary/i');
  pending[0].answer({ContactFlowSummaryList: [{Id: 'a'}], NextToken: 't/1'});
  await tick();
  assert.equal(pending[1].path, '/contact-flows-summary/i?nextToken=t%2F1');
  pending[1].answer({ContactFlowSummaryList: [{Id: 'b'}], NextToken: 't2'});
  await tick();
  assert.equal(pending[2].path, '/contact-flows-summary/i?nextToken=t2');
  pending[2].answer({ContactFlowSummaryList: [{Id: 'c'}]});
  assert.deepEqual((await listed).map(item => item.Id), ['a', 'b', 'c']);
  const broken = connectPages(request, 'us-east-1', '/instance', 'InstanceSummaryList');
  await tick();
  pending[3].answer({});
  await assert.rejects(broken, /Unexpected InstanceSummaryList/);
});

test('changing the instance drops the previous instance flows that resolve last', async () => {
  const {request, pending} = deferred();
  const view = new ConnectTasksView(request, 'us-east-1');
  view.load();
  pending[0].answer({InstanceSummaryList: [{Id: 'one'}, {Id: 'two'}]});
  await tick();
  assert.equal(view.state.instances.length, 2);
  view.selectInstance('one');
  view.selectInstance('two');
  await tick();
  assert.equal(pending[1].path, '/contact-flows-summary/one');
  assert.equal(pending[2].path, '/contact-flows-summary/two');
  pending[2].answer({ContactFlowSummaryList: [{Id: 'flow-two'}]});
  await tick();
  pending[1].answer({ContactFlowSummaryList: [{Id: 'flow-one'}]});
  await tick();
  assert.equal(view.state.instanceId, 'two');
  assert.deepEqual(view.state.flows.map(flow => flow.Id), ['flow-two']);
  assert.equal(view.state.flowsError, null);
});

test('a contact described for a previous instance is not shown under the new one', async () => {
  const {request, pending} = deferred();
  const view = new ConnectTasksView(request, 'us-east-1');
  view.selectInstance('one');
  pending[0].answer({ContactFlowSummaryList: []});
  await tick();
  view.describe('c-1');
  await tick();
  assert.equal(pending[1].path, '/contacts/one/c-1');
  view.selectInstance('two');
  pending[2].answer({ContactFlowSummaryList: []});
  await tick();
  pending[1].answer({Contact: {Id: 'c-1'}});
  await tick();
  assert.equal(view.state.instanceId, 'two');
  assert.equal(view.state.contactId, null);
  assert.equal(view.state.contact, null);
});

test('a start describes the new contact, a stop answers 200 with no body and reads it again', async () => {
  const {request, pending} = deferred();
  const view = new ConnectTasksView(request, 'us-east-1');
  view.selectInstance('one');
  pending[0].answer({ContactFlowSummaryList: [{Id: 'f'}]});
  await tick();
  const started = view.start({flowId: 'f', name: 'task', attributes: 'tier=gold'});
  await tick();
  assert.equal(pending[1].method, 'PUT');
  assert.deepEqual(pending[1].input, {InstanceId: 'one', ContactFlowId: 'f', Name: 'task', Attributes: {tier: 'gold'}});
  pending[1].answer({ContactId: 'c-1'});
  await tick();
  assert.equal(pending[2].path, '/contacts/one/c-1');
  pending[2].answer({Contact: {Id: 'c-1', QueueInfo: {Id: 'q'}}});
  await started;
  assert.equal(view.state.contact.QueueInfo.Id, 'q');
  const stopped = view.stop();
  await tick();
  assert.deepEqual(pending[3].input, {InstanceId: 'one', ContactId: 'c-1'});
  pending[3].answer('', 200);
  await tick();
  pending[4].answer({Contact: {Id: 'c-1', DisconnectReason: 'API', DisconnectTimestamp: 1}});
  await stopped;
  assert.equal(view.state.contact.DisconnectReason, 'API');
  assert.equal(view.state.stopping, false);
  // A second stop is refused and the error stays beside the contact.
  const again = view.stop();
  await tick();
  pending[5].answer({Message: 'The contact is not active.'}, 410);
  await again;
  assert.equal(view.state.stopError, 'The contact is not active.');
  assert.equal(view.state.contact.DisconnectReason, 'API');
});

test('a refused flow keeps its problems, and a refused start keeps its own error', async () => {
  const {request, pending} = deferred();
  const view = new ConnectTasksView(request, 'us-east-1');
  view.selectInstance('one');
  pending[0].answer({ContactFlowSummaryList: []});
  await tick();
  const created = view.createFlow({name: 'bad', content: '{}'});
  await tick();
  pending[1].answer({message: 'The flow is not valid.', problems: [{message: 'Actions must be a non-empty list.'}]}, 400);
  await created;
  assert.equal(view.state.createError, 'The flow is not valid. Actions must be a non-empty list.');
  await view.start({flowId: 'f', name: 'task', attributes: 'bad key=1'});
  assert.match(view.state.startError, /Attribute keys/);
  assert.equal(view.state.createError, 'The flow is not valid. Actions must be a non-empty list.');
  const good = view.createFlow({name: 'good', content: sampleFlow});
  await tick();
  pending[2].answer({ContactFlowId: 'new'});
  await tick();
  assert.equal(pending[3].path, '/contact-flows-summary/one');
  pending[3].answer({ContactFlowSummaryList: [{Id: 'new'}]});
  await good;
  assert.equal(view.state.created, 'new');
  assert.deepEqual(view.state.flows.map(flow => flow.Id), ['new']);
});
