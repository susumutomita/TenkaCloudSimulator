import assert from 'node:assert/strict';
import test from 'node:test';
import {PushView, channelInput, notFound, pushApps, pushChannel, pushOperations, pushPanel, sendInput, sinkPath} from '../src/push-messaging.mjs';

// A fake request whose answers the test releases one by one, in any order.
// Like the console's request, a non-2xx answer rejects with "<status>: ...".
function deferred() {
  const pending = [];
  const request = (path, init = {}) => new Promise((resolve, reject) => {
    pending.push({path, init, answer: (body, status = 200, code) => {
      const text = body === undefined ? '' : typeof body === 'string' ? body : JSON.stringify(body);
      if (status >= 400) {
        const error = Error(status + ': ' + text);
        error.code = code;
        reject(error);
      } else resolve({ok: true, status, text: async () => text});
    }});
  });
  return {request, pending};
}

const tick = () => new Promise(resolve => setTimeout(resolve, 0));
const take = (pending, path) => {
  const index = pending.findIndex(p => p.path === path);
  assert.notEqual(index, -1, 'no request for ' + path + ' in ' + pending.map(p => p.path));
  return pending.splice(index, 1)[0];
};
const gcm = {ApplicationId: 'a', Platform: 'GCM', Enabled: true, DefaultAuthenticationMethod: 'KEY', Version: 1};

test('the panel needs the pinpoint model and every operation it calls', () => {
  const service = {model: 'pinpoint', operations: ['CreateApp', 'GetApp', 'DeleteApp', ...pushOperations]};
  assert.equal(pushPanel(service), true);
  for (const operation of pushOperations) assert.equal(pushPanel({...service, operations: service.operations.filter(o => o !== operation)}), false, operation);
  assert.equal(pushPanel({...service, model: 'pinpoint-sms-voice-v2'}), false);
  assert.equal(pushPanel(undefined), false);
});

test('request bodies carry only what the form holds', () => {
  assert.deepEqual(channelInput('GCM', {enabled: true, ApiKey: 'k', ServiceJson: '', Certificate: 'ignored'}), {Enabled: true, ApiKey: 'k'});
  assert.deepEqual(channelInput('APNS', {enabled: false, method: 'TOKEN', TokenKey: 'k', TokenKeyId: 'i', TeamId: 't', BundleId: 'b'}),
    {Enabled: false, DefaultAuthenticationMethod: 'TOKEN', TokenKey: 'k', TokenKeyId: 'i', TeamId: 't', BundleId: 'b'});
  assert.deepEqual(sendInput({channel: 'APNS', addresses: ' one \n\ntwo', title: 'T', body: ''}),
    {MessageConfiguration: {DefaultPushNotificationMessage: {Title: 'T'}}, Addresses: {one: {ChannelType: 'APNS'}, two: {ChannelType: 'APNS'}}});
  assert.throws(() => sendInput({channel: 'GCM', addresses: ' \n '}), /at least one/);
  assert.throws(() => sendInput({channel: 'GCM', addresses: Array.from({length: 101}, (_, i) => 't' + i).join('\n')}), /100/);
  assert.throws(() => sendInput({channel: 'SMS', addresses: 'x'}), /GCM or APNS/);
  assert.equal(sinkPath('us-east-1', 'ab'), '/_simulator/v1/push/sink/us-east-1/ab/messages');
  assert.equal(notFound({message: '404: {"Message":"Channel not found"}'}), true);
  assert.equal(notFound({code: 'NotFoundException', message: 'x'}), true);
  assert.equal(notFound({message: '403: denied'}), false);
});

test('the project list follows every NextToken; the first page has none', async () => {
  const {request, pending} = deferred();
  const listed = pushApps(request, 'ap-northeast-1');
  await tick();
  assert.equal(pending[0].path, '/v1/apps');
  assert.equal(pending[0].init.headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.equal(pending[0].init.headers['X-Simulator-Service'], 'mobiletargeting');
  pending.shift().answer({Item: [{Id: 'a'}], NextToken: '5'});
  await tick();
  assert.equal(pending[0].path, '/v1/apps?token=5');
  pending.shift().answer({Item: [{Id: 'b'}], NextToken: '9'});
  await tick();
  assert.equal(pending[0].path, '/v1/apps?token=9');
  pending.shift().answer({Item: [{Id: 'c'}]});
  assert.deepEqual((await listed).map(app => app.Id), ['a', 'b', 'c']);
  const broken = pushApps(request, 'us-east-1');
  await tick();
  pending.shift().answer({Items: []});
  await assert.rejects(broken, /Unexpected GetApps/);
});

test('an unconfigured channel is null; other failures stay errors', async () => {
  const {request, pending} = deferred();
  const missing = pushChannel(request, 'us-east-1', 'a', 'GCM');
  await tick();
  assert.equal(pending[0].path, '/v1/apps/a/channels/gcm');
  pending.shift().answer({Message: 'Channel not found'}, 404, 'NotFoundException');
  assert.equal(await missing, null);
  const denied = pushChannel(request, 'us-east-1', 'a', 'APNS');
  await tick();
  assert.equal(pending[0].path, '/v1/apps/a/channels/apns');
  pending.shift().answer({Message: 'denied'}, 403, 'ForbiddenException');
  await assert.rejects(denied, /^Error: 403/);
});

test('a late answer for the previous project never shows under the next one', async () => {
  const {request, pending} = deferred();
  const states = [];
  const view = new PushView(request, 'us-east-1', s => states.push(s));
  const first = view.selectApp('a');
  await tick();
  const second = view.selectApp('b');
  await tick();
  // Answer b first, then a's late answers.
  take(pending, '/v1/apps/b/channels/gcm').answer({...gcm, ApplicationId: 'b'});
  take(pending, '/v1/apps/b/channels/apns').answer({Message: 'Channel not found'}, 404, 'NotFoundException');
  take(pending, sinkPath('us-east-1', 'b')).answer({messages: [{address: 'b-device'}]});
  await second;
  take(pending, '/v1/apps/a/channels/gcm').answer({...gcm, ApplicationId: 'a', Version: 7});
  take(pending, '/v1/apps/a/channels/apns').answer({...gcm, Platform: 'APNS', ApplicationId: 'a'});
  take(pending, sinkPath('us-east-1', 'a')).answer({messages: [{address: 'a-device'}]});
  await first;
  assert.equal(view.state.app, 'b');
  assert.equal(view.state.channels.GCM.ApplicationId, 'b');
  assert.equal(view.state.channels.APNS, null);
  assert.deepEqual(view.state.records, [{address: 'b-device'}]);
  assert.ok(states.every(s => s.app !== 'b' || !s.channels.GCM || s.channels.GCM.ApplicationId === 'b'));
});

test('a send captures its project and the records reload; an empty 204 clears them', async () => {
  const {request, pending} = deferred();
  const view = new PushView(request, 'us-east-1');
  view.selectApp('a');
  await tick();
  take(pending, '/v1/apps/a/channels/gcm').answer(gcm);
  take(pending, '/v1/apps/a/channels/apns').answer({Message: 'Channel not found'}, 404, 'NotFoundException');
  take(pending, sinkPath('us-east-1', 'a')).answer({messages: []});
  await tick();
  const sent = view.send({channel: 'GCM', addresses: 'device', title: 'Hi', body: 'There'});
  await tick();
  const post = take(pending, '/v1/apps/a/messages');
  assert.equal(post.init.method, 'POST');
  assert.deepEqual(JSON.parse(post.init.body).Addresses, {device: {ChannelType: 'GCM'}});
  assert.equal(view.state.sending, true);
  post.answer({ApplicationId: 'a', RequestId: 'r', Result: {device: {DeliveryStatus: 'SUCCESSFUL', StatusCode: 200}}});
  await tick();
  take(pending, sinkPath('us-east-1', 'a')).answer({messages: [{address: 'device', deliveryStatus: 'SUCCESSFUL'}]});
  await sent;
  assert.equal(view.state.sent.device.DeliveryStatus, 'SUCCESSFUL');
  assert.equal(view.state.records.length, 1);
  assert.equal(view.state.sending, false);

  const cleared = view.clearRecords();
  await tick();
  const del = take(pending, sinkPath('us-east-1', 'a'));
  assert.equal(del.init.method, 'DELETE');
  del.answer(undefined, 204);
  await tick();
  take(pending, sinkPath('us-east-1', 'a')).answer({messages: []});
  await cleared;
  assert.deepEqual(view.state.records, []);
  assert.equal(view.state.recordsError, null);
});

test('a write answered after the selection changed reports nothing on the new project', async () => {
  const {request, pending} = deferred();
  const view = new PushView(request, 'us-east-1');
  view.selectApp('a');
  await tick();
  pending.splice(0).forEach(p => p.answer({messages: []}));
  await tick();
  const saving = view.saveChannel('GCM', {enabled: true, ApiKey: 'k'});
  const failing = view.send({channel: 'GCM', addresses: 'd'});
  await tick();
  const put = take(pending, '/v1/apps/a/channels/gcm');
  assert.equal(put.init.method, 'PUT');
  assert.deepEqual(JSON.parse(put.init.body), {Enabled: true, ApiKey: 'k'});
  const post = take(pending, '/v1/apps/a/messages');
  view.selectApp('b');
  await tick();
  put.answer(gcm);
  post.answer({Message: 'Application not found'}, 404, 'NotFoundException');
  await saving;
  await failing;
  assert.equal(view.state.app, 'b');
  assert.equal(view.state.saved, null);
  assert.equal(view.state.saveError, null);
  assert.equal(view.state.sendError, null);
  assert.ok(pending.every(p => !p.path.includes('/apps/a/')), 'no reload of the previous project');
});

test('each section keeps its own error', async () => {
  const {request, pending} = deferred();
  const view = new PushView(request, 'us-east-1');
  view.selectApp('a');
  await tick();
  take(pending, '/v1/apps/a/channels/gcm').answer({Message: 'boom'}, 500);
  take(pending, '/v1/apps/a/channels/apns').answer(gcm);
  take(pending, sinkPath('us-east-1', 'a')).answer({messages: []});
  await tick();
  assert.match(view.state.channelsError, /^500/);
  const failed = view.send({channel: 'GCM', addresses: 'd'});
  await tick();
  take(pending, '/v1/apps/a/messages').answer({Message: 'Endpoints are not supported'}, 400, 'BadRequestException');
  await failed;
  assert.match(view.state.sendError, /^400/);
  assert.match(view.state.channelsError, /^500/, 'a later failure elsewhere does not hide the channel error');
  await view.send({channel: 'GCM', addresses: ''});
  assert.match(view.state.sendError, /at least one/);
});
