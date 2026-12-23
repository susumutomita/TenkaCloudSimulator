import assert from 'node:assert/strict';
import test from 'node:test';
import {ChannelView, MeetingView, channelOperations, chimeCall, chimePanel, errorMessage, listAll, meetingOperations, readBody,
  validArn, validExternal, validMeetingId, validName} from '../src/chime-sdk.mjs';

// A fake request whose answers the test releases one by one, in any order.
function deferred() {
  const pending = [];
  const request = (path, init) => new Promise((resolve, reject) => {
    const entry = {path, init, answer: (body, status = 200) => resolve({ok: status < 400, status, text: async () => typeof body === 'string' ? body : JSON.stringify(body)})};
    init.signal?.addEventListener('abort', () => { entry.aborted = true; reject(Object.assign(Error('aborted'), {name: 'AbortError'})); });
    pending.push(entry);
  });
  return {request, pending};
}
const tick = () => new Promise(resolve => setTimeout(resolve, 0));
const M1 = '11111111-1111-4111-8111-111111111111', M2 = '22222222-2222-4222-8222-222222222222';
const app = 'arn:aws:chime:us-east-1:000000000000:app-instance/app';
const user = id => app + '/user/' + id;

test('the panel needs its model and every operation it calls', () => {
  assert.equal(chimePanel({model: 'chime-sdk-meetings', operations: meetingOperations}), true);
  assert.equal(chimePanel({model: 'chime-sdk-messaging', operations: channelOperations}), true);
  for (const op of meetingOperations) assert.equal(chimePanel({model: 'chime-sdk-meetings', operations: meetingOperations.filter(o => o !== op)}), false, op);
  for (const op of channelOperations) assert.equal(chimePanel({model: 'chime-sdk-messaging', operations: channelOperations.filter(o => o !== op)}), false, op);
  assert.equal(chimePanel({model: 'chime-sdk-voice', operations: meetingOperations}), false);
  assert.equal(chimePanel(undefined), false);
});

test('inputs follow the documented patterns', () => {
  for (const good of ['ab', 'Team standup (1)', 'é'.repeat(64)]) assert.equal(validExternal(good), true, good);
  for (const bad of ['a', 'x'.repeat(65), 'AWS:x', 'a~b', 'a\u0000b', undefined]) assert.equal(validExternal(bad), false, String(bad));
  assert.equal(validMeetingId(M1), true);
  assert.equal(validMeetingId('not-a-meeting'), false);
  assert.equal(validArn(app), true);
  assert.equal(validArn('app'), false);
  assert.equal(validName('tab\tok'), true);
  for (const bad of ['', 'a\u0000', 'a\u007f', 'x'.repeat(257)]) assert.equal(validName(bad), false, JSON.stringify(bad));
});

test('a call sends the chime service, Region and bearer; 201 and 204 with empty bodies are empty answers', async () => {
  assert.deepEqual(readBody(''), {});
  assert.deepEqual(readBody('[1]'), {unreadable: true});
  assert.equal(errorMessage(403, readBody('{"Message":"No."}')), 'No.');
  assert.equal(errorMessage(502, readBody('<html>')), 'HTTP 502');
  const {request, pending} = deferred();
  const call = chimeCall(request, 'us-west-2', 'DELETE', '/meetings/' + M1, {bearer: user('a')});
  pending[0].answer('', 204);
  assert.deepEqual(await call, {});
  assert.equal(pending[0].init.headers['X-Simulator-Service'], 'chime');
  assert.equal(pending[0].init.headers['X-Simulator-Region'], 'us-west-2');
  assert.equal(pending[0].init.headers['x-amz-chime-bearer'], user('a'));
  assert.equal(pending[0].init.body, undefined);
  const created = chimeCall(request, 'us-east-1', 'POST', '/channels/x/memberships', {input: {MemberArn: user('b')}});
  pending[1].answer('', 201);
  assert.deepEqual(await created, {});
  const refused = chimeCall(request, 'us-east-1', 'GET', '/meetings/' + M1);
  pending[2].answer({Message: 'The meeting does not exist.'}, 404);
  await assert.rejects(refused, /does not exist/);
});

test('lists follow every NextToken and keep the first page tokenless', async () => {
  const {request, pending} = deferred();
  const all = listAll(request, 'us-east-1', '/meetings/' + M1 + '/attendees', 'Attendees');
  pending[0].answer({Attendees: [{AttendeeId: 'a'}], NextToken: 'n/1'});
  await tick();
  pending[1].answer({Attendees: [{AttendeeId: 'b'}], NextToken: 'n2'});
  await tick();
  pending[2].answer({Attendees: [{AttendeeId: 'c'}]});
  assert.deepEqual((await all).map(a => a.AttendeeId), ['a', 'b', 'c']);
  assert.equal(pending[0].path, '/meetings/' + M1 + '/attendees');
  assert.equal(pending[1].path, '/meetings/' + M1 + '/attendees?next-token=n%2F1');
  assert.equal(pending[2].path, '/meetings/' + M1 + '/attendees?next-token=n2');
  const channels = listAll(request, 'us-east-1', '/channels?app-instance-arn=x', 'Channels');
  pending[3].answer({Channels: [], NextToken: 't'});
  await tick();
  assert.equal(pending[4].path, '/channels?app-instance-arn=x&next-token=t');
  pending[4].answer({Channels: [{ChannelArn: 'c'}]});
  assert.equal((await channels).length, 1);
  const broken = listAll(request, 'us-east-1', '/channels?app-instance-arn=x', 'Channels');
  pending[5].answer({Other: []});
  await assert.rejects(broken, /Unexpected/);
});

test('opening another meeting drops the first meeting answer that arrives last, and errors stay per section', async () => {
  const {request, pending} = deferred();
  const view = new MeetingView(request, 'us-east-1');
  const first = view.open(M1);
  const second = view.open(M2);
  assert.ok(pending[0].aborted && pending[1].aborted, 'the first loads are aborted');
  pending[2].answer({Meeting: {MeetingId: M2, ExternalMeetingId: 'two'}});
  pending[3].answer({Message: 'listing failed'}, 500);
  await Promise.all([first, second]);
  assert.equal(view.state.meeting.MeetingId, M2);
  assert.equal(view.state.meetingError, null);
  assert.equal(view.state.attendeeError, 'listing failed');
  // A write for the old meeting that fails after the selection moved is not shown on the new one.
  const {request: r2, pending: p2} = deferred();
  const v2 = new MeetingView(r2, 'us-east-1');
  const opened = v2.open(M1);
  p2[0].answer({Meeting: {MeetingId: M1}});
  p2[1].answer({Attendees: []});
  await opened;
  const add = v2.addAttendee('alice');
  const moved = v2.open(M2);
  p2[2].answer({Message: 'limit'}, 400);
  p2[3].answer({Meeting: {MeetingId: M2}});
  p2[4].answer({Attendees: [{AttendeeId: 'x'}]});
  await Promise.all([add, moved]);
  assert.equal(v2.state.writeError, null);
  assert.equal(v2.state.meeting.MeetingId, M2);
  assert.equal(v2.state.attendees.length, 1);
});

test('creating a meeting opens it; deleting it answers 204 and clears it', async () => {
  const {request, pending} = deferred();
  const view = new MeetingView(request, 'us-east-1');
  const created = view.create('standup', 'us-east-1');
  const input = JSON.parse(pending[0].init.body);
  assert.match(input.ClientRequestToken, /^console-[0-9a-f]{32}$/);
  assert.equal(input.MediaRegion, 'us-east-1');
  pending[0].answer({Meeting: {MeetingId: M1}});
  await tick();
  pending[1].answer({Meeting: {MeetingId: M1, ExternalMeetingId: 'standup'}});
  pending[2].answer({Attendees: []});
  await created;
  assert.equal(view.state.notice, 'created');
  const removed = view.deleteMeeting();
  assert.equal(pending[3].init.method, 'DELETE');
  pending[3].answer('', 204);
  await removed;
  assert.equal(view.state.meetingId, null);
  assert.equal(view.state.notice, 'deleted');
  await view.create('aws:reserved', 'us-east-1');
  assert.equal(view.state.writeError, 'Invalid meeting input.');
  assert.equal(pending.length, 4);
});

test('channels: changing the channel drops the old membership answer, and a write reloads only the current channel', async () => {
  const {request, pending} = deferred();
  const view = new ChannelView(request, 'us-east-1');
  const scoped = view.scope(app, user('mod'));
  assert.equal(pending[0].init.headers['x-amz-chime-bearer'], user('mod'));
  pending[0].answer({Channels: [{ChannelArn: app + '/channel/a'}], NextToken: 'p2'});
  await tick();
  pending[1].answer({Channels: [{ChannelArn: app + '/channel/b'}]});
  await scoped;
  assert.equal(view.state.channels.length, 2);
  const a = view.select(app + '/channel/a');
  const b = view.select(app + '/channel/b');
  assert.ok(pending[2].aborted);
  pending[3].answer({ChannelMemberships: [{Member: {Arn: user('b1')}}]});
  await Promise.all([a, b]);
  assert.deepEqual(view.state.members.map(m => m.Member.Arn), [user('b1')]);
  const added = view.addMember(user('x'));
  assert.equal(pending[4].path, '/channels/' + encodeURIComponent(app + '/channel/b') + '/memberships');
  pending[4].answer('', 201);
  await tick();
  pending[5].answer({ChannelMemberships: [{Member: {Arn: user('b1')}}, {Member: {Arn: user('x')}}]});
  await added;
  assert.equal(view.state.members.length, 2);
  const refused = view.removeMember(user('b1'));
  pending[6].answer({Message: 'Members can remove only themselves.'}, 403);
  await refused;
  assert.equal(view.state.writeError, 'Members can remove only themselves.');
  assert.equal(view.state.memberError, null);
  const gone = view.deleteChannel();
  pending[7].answer('', 204);
  await tick();
  assert.equal(view.state.channelArn, null);
  pending[8].answer({Channels: [{ChannelArn: app + '/channel/a'}]});
  await gone;
  assert.equal(view.state.channels.length, 1);
});

test('a new bearer drops the channel list of the previous bearer', async () => {
  const {request, pending} = deferred();
  const view = new ChannelView(request, 'us-east-1');
  const first = view.scope(app, user('one'));
  const second = view.scope(app, user('two'));
  pending[1].answer({Message: 'forbidden'}, 403);
  await Promise.all([first, second]);
  assert.ok(pending[0].aborted);
  assert.equal(view.state.channelError, 'forbidden');
  assert.deepEqual(view.state.channels, []);
  view.dispose();
});
