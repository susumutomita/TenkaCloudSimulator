import assert from 'node:assert/strict';
import test from 'node:test';
import {ScheduleView, errorMessage, kindText, liveCall, readBody, schedulePanel, scheduleOperations, startText, switchAction, validName, validTime} from '../src/medialive-schedule.mjs';

// A fake request whose answers the test releases one by one, in any order.
function deferred() {
  const pending = [];
  const request = (path, init) => new Promise((resolve, reject) => {
    init.signal?.addEventListener('abort', () => reject(Object.assign(Error('aborted'), {name: 'AbortError'})));
    pending.push({path, method: init.method, body: init.body ? JSON.parse(init.body) : undefined, headers: init.headers,
      answer: (body, status = 200, type = '') => resolve({ok: status < 400, status, headers: {get: name => name === 'x-amzn-errortype' ? type : null},
        text: async () => typeof body === 'string' ? body : JSON.stringify(body)})});
  });
  return {request, pending};
}

const tick = () => new Promise(resolve => setTimeout(resolve, 0));
const channel = (id, names) => ({id, name: 'ch-' + id, state: 'IDLE', inputAttachments: names.map(n => ({inputId: 'in' + n, inputAttachmentName: n}))});

test('the panel needs the model and every operation it calls', () => {
  const service = {model: 'medialive', operations: [...scheduleOperations, 'CreateChannel']};
  assert.equal(schedulePanel(service), true);
  for (const operation of scheduleOperations) assert.equal(schedulePanel({...service, operations: service.operations.filter(name => name !== operation)}), false, operation);
  assert.equal(schedulePanel({...service, model: 'mediaconnect'}), false);
  assert.equal(schedulePanel(undefined), false);
});

test('inputs follow the documented time format', () => {
  for (const good of ['2030-01-01T00:00:00.000Z', '2026-12-24T23:59:59.999Z']) assert.equal(validTime(good), true, good);
  for (const bad of ['2030-01-01T00:00:00Z', '2030-13-01T00:00:00.000Z', '', '2030-01-01 00:00:00.000Z']) assert.equal(validTime(bad), false, bad);
  assert.equal(validName('open'), true);
  assert.equal(validName(''), false);
  assert.equal(validName('a\u0007'), false);
});

test('actions and errors render', () => {
  const a = switchAction('open', '2030-01-01T00:00:00.000Z', 'main');
  assert.equal(startText(a), '2030-01-01T00:00:00.000Z');
  assert.equal(kindText(a), 'input switch to main');
  assert.equal(startText({scheduleActionStartSettings: {followModeScheduleActionStartSettings: {referenceActionName: 'open', followPoint: 'END'}}}), 'after open (END)');
  assert.equal(startText({scheduleActionStartSettings: {immediateModeScheduleActionStartSettings: {}}}), 'immediate');
  assert.equal(startText({}), '-');
  assert.equal(kindText({scheduleActionSettings: {pauseStateSettings: {}}}), 'pauseStateSettings');
  assert.equal(kindText({}), '-');
  assert.deepEqual(readBody(''), {});
  assert.deepEqual(readBody('[]'), {unreadable: true});
  assert.deepEqual(readBody('{'), {unreadable: true});
  assert.equal(errorMessage(422, {message: 'bad', validationErrors: [{elementPath: 'creates', errorMessage: 'no'}]}, 'UnprocessableEntityException:x'),
    'UnprocessableEntityException: bad (creates: no)');
  assert.equal(errorMessage(500, {unreadable: true}, ''), 'HTTP 500');
});

test('starting a channel reads the new state, and a refusal shows', async () => {
  const {request, pending} = deferred();
  const view = new ScheduleView(request, 'us-east-1');
  view.state = {...view.state, channels: [channel('1', ['a'])], channel: '1'};
  const started = view.run('start');
  assert.deepEqual([pending[0].method, pending[0].path], ['POST', '/prod/channels/1/start']);
  pending[0].answer({id: '1', state: 'STARTING'});
  await tick();
  pending[1].answer({channels: [{...channel('1', ['a']), state: 'STARTING'}]});
  pending[2].answer({alerts: []});
  await started;
  assert.equal(view.state.channels[0].state, 'STARTING');
  assert.equal(view.state.busy, false);
  // A refresh shows that the start failed, and why.
  const refreshed = view.load();
  assert.equal(view.state.channels.length, 1, 'the panel of the channel stays while it is read again');
  pending[3].answer({channels: [channel('1', ['a'])]});
  assert.equal(pending[4].path, '/prod/channels/1/alerts');
  pending[4].answer({alerts: [{id: 'x', alertType: 'Audio Not Detected', state: 'SET'}], nextToken: 'a/b'});
  await tick();
  assert.equal(pending[5].path, '/prod/channels/1/alerts?nextToken=a%2Fb');
  pending[5].answer({alerts: [{id: 'y', alertType: 'Output Group is Paused', state: 'CLEARED'}]});
  await refreshed;
  assert.deepEqual([view.state.channels[0].state, ...view.state.alerts.map(a => a.id)], ['IDLE', 'x', 'y']);
  const stopped = view.run('stop');
  pending[6].answer({message: 'not running'}, 409, 'ConflictException');
  await stopped;
  assert.equal(view.state.writeError, 'ConflictException: not running');
});

test('calls carry the routing headers and a JSON body only when there is one', async () => {
  const {request, pending} = deferred();
  const call = liveCall(request, 'ap-northeast-1', 'DELETE', '/prod/channels/1/schedule');
  await tick();
  assert.equal(pending[0].headers['X-Simulator-Service'], 'medialive');
  assert.equal(pending[0].headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.equal(pending[0].body, undefined);
  pending[0].answer('');
  assert.deepEqual(await call, {});
});

async function loaded() {
  const {request, pending} = deferred();
  const view = new ScheduleView(request, 'us-east-1', () => {});
  const load = view.load();
  await tick();
  assert.equal(pending[0].path, '/prod/channels');
  pending[0].answer({channels: [channel('1', ['main', 'slate'])], nextToken: 'n1'});
  await tick();
  assert.equal(pending[1].path, '/prod/channels?nextToken=n1');
  pending[1].answer({channels: [channel('2', [])]});
  await load;
  return {view, pending};
}

test('the schedule follows every nextToken and a channel change drops the old answer', async () => {
  const {view, pending} = await loaded();
  assert.deepEqual(view.state.channels.map(c => c.id), ['1', '2']);
  const first = view.select('1');
  await tick();
  assert.equal(pending[2].path, '/prod/channels/1/schedule');
  assert.equal(pending[3].path, '/prod/channels/1/alerts');
  const second = view.select('2');
  await tick();
  pending[4].answer({scheduleActions: [], nextToken: 't'});
  pending[5].answer({alerts: [{id: 'of 2'}]});
  await tick();
  assert.equal(pending[6].path, '/prod/channels/2/schedule?nextToken=t');
  pending[6].answer({scheduleActions: [switchAction('x', '2030-01-01T00:00:00.000Z', 'main')]});
  await second;
  await first;
  assert.equal(view.state.channel, '2');
  assert.deepEqual(view.state.actions.map(a => a.actionName), ['x']);
  assert.deepEqual(view.state.alerts, [{id: 'of 2'}]);
  assert.deepEqual(view.attachments(), []);
});

test('writes keep their own errors and are shown only for the channel they were sent for', async () => {
  const {view, pending} = await loaded();
  const select = view.select('1');
  await tick();
  pending[2].answer({scheduleActions: []});
  pending[3].answer({alerts: []});
  await select;
  assert.deepEqual(view.attachments(), ['main', 'slate']);
  await view.addSwitch('bad', 'not a time', 'main');
  assert.equal(pending.length, 4, 'an invalid time is not sent');
  const add = view.addSwitch('open', '2030-01-01T00:00:00.000Z', 'main');
  await tick();
  assert.deepEqual(pending[4].body, {creates: {scheduleActions: [switchAction('open', '2030-01-01T00:00:00.000Z', 'main')]}});
  pending[4].answer({message: 'no such attachment', validationErrors: [{elementPath: 'creates', errorMessage: 'x'}]}, 422, 'UnprocessableEntityException');
  await add;
  assert.match(view.state.writeError, /UnprocessableEntityException: no such attachment \(creates: x\)/);
  assert.equal(view.state.busy, false);
  const del = view.deleteActions(['open']);
  await tick();
  assert.deepEqual(pending[5].body, {deletes: {actionNames: ['open']}});
  pending[5].answer({creates: {scheduleActions: []}, deletes: {scheduleActions: []}});
  await tick();
  pending[6].answer({scheduleActions: []});
  await del;
  assert.equal(view.state.message, 'Deleted open');
  assert.equal(view.state.writeError, null);
  // A write whose channel was deselected meanwhile reports nothing.
  const clear = view.clear();
  await tick();
  assert.equal(pending[7].method, 'DELETE');
  const other = view.select('2');
  await tick();
  pending[7].answer('');
  await clear;
  assert.equal(view.state.message, null);
  pending[8].answer({scheduleActions: []});
  pending[9].answer({alerts: []});
  await other;
  await view.deleteActions([]);
  assert.equal(pending.length, 10);
});

test('failures of the lists are reported and disposal silences later answers', async () => {
  const {request, pending} = deferred();
  const states = [];
  const view = new ScheduleView(request, 'us-east-1', state => states.push(state));
  const load = view.load();
  await tick();
  pending[0].answer({message: 'denied'}, 403, 'ForbiddenException');
  await load;
  assert.equal(view.state.listError, 'ForbiddenException: denied');
  await view.clear();
  assert.equal(pending.length, 1, 'no write without a channel');
  const select = view.select('9');
  await tick();
  pending[1].answer({message: 'missing'}, 404, 'NotFoundException');
  pending[2].answer({message: 'no'}, 403, 'ForbiddenException');
  await select;
  assert.equal(view.state.scheduleError, 'NotFoundException: missing');
  assert.equal(view.state.alertError, 'ForbiddenException: no');
  const broken = view.select('8');
  await tick();
  pending[3].answer({nothing: true});
  pending[4].answer({alerts: []});
  await broken;
  assert.match(view.state.scheduleError, /scheduleActions is missing/);
  assert.equal(view.state.alertError, null);
  const reload = view.load();
  await tick();
  const count = states.length;
  view.dispose();
  await reload;
  assert.equal(states.length, count);
});

test('a rejection from the console request is shown with the service message', async () => {
  const thrown = Object.assign(Error('422: {"Message":"bad","validationErrors":[{"elementPath":"creates","errorMessage":"no"}]}'), {code: 'UnprocessableEntityException'});
  await assert.rejects(liveCall(async () => {throw thrown;}, 'us-east-1', 'GET', '/prod/channels'), {message: 'UnprocessableEntityException: bad (creates: no)'});
  const other = Error('network down');
  await assert.rejects(liveCall(async () => {throw other;}, 'us-east-1', 'GET', '/prod/channels'), other);
  const text = Object.assign(Error('502: gateway'), {code: ''});
  await assert.rejects(liveCall(async () => {throw text;}, 'us-east-1', 'GET', '/prod/channels'), text);
});
