// Native Amazon Chime SDK meetings and messaging channel calls. The simulator
// has no media server and no messaging session: meetings carry no media
// placement, join tokens are accepted by nothing, and channels hold no messages.
export const meetingOperations = ['CreateMeeting', 'GetMeeting', 'DeleteMeeting', 'CreateAttendee', 'ListAttendees', 'DeleteAttendee'];
export const channelOperations = ['CreateChannel', 'ListChannels', 'DeleteChannel', 'CreateChannelMembership', 'ListChannelMemberships', 'DeleteChannelMembership'];
export const mediaRegions = ['af-south-1', 'ap-northeast-1', 'ap-northeast-2', 'ap-south-1', 'ap-southeast-1', 'ap-southeast-2', 'ca-central-1',
  'eu-central-1', 'eu-north-1', 'eu-south-1', 'eu-west-1', 'eu-west-2', 'eu-west-3', 'sa-east-1', 'us-east-1', 'us-east-2', 'us-west-1', 'us-west-2'];
const maxPages = 200;
// The documented ExternalMeetingId and ExternalUserId pattern, 2 to 64 characters.
const external = /^[-_&@+=,(){}[\]/«».:|'"#a-zA-Z0-9À-ÿ\s]{2,64}$/;
const meetingId = /^[a-fA-F0-9]{8}(?:-[a-fA-F0-9]{4}){3}-[a-fA-F0-9]{12}$/;
const chimeArn = /^arn:[a-z0-9-.]{1,63}:[a-z0-9-.]{0,63}:[a-z0-9-.]{0,63}:[a-z0-9-.]{0,63}:[^/].{0,1023}$/;

export function chimePanel(service) {
  const needs = service?.model === 'chime-sdk-meetings' ? meetingOperations : service?.model === 'chime-sdk-messaging' ? channelOperations : null;
  return Boolean(needs) && needs.every(operation => service.operations?.includes(operation));
}

export function validExternal(value) { const text = String(value ?? ''); return external.test(text) && !text.toLowerCase().startsWith('aws:'); }
export function validMeetingId(value) { return meetingId.test(String(value ?? '')); }
export function validArn(value) { const text = String(value ?? ''); return text.length >= 5 && text.length <= 1600 && chimeArn.test(text); }
export function validName(value) { const text = String(value ?? ''); return text.length >= 1 && text.length <= 256 && !/[\u0000-\u0008\u000b\u000c\u000e-\u001f\u007f]/.test(text); }

export function readBody(text) {
  if (!text || !text.trim()) return {};
  try {
    const body = JSON.parse(text);
    return body && typeof body === 'object' && !Array.isArray(body) ? body : {unreadable: true};
  } catch {
    return {unreadable: true};
  }
}

export function errorMessage(status, body) {
  return (body && !body.unreadable && (body.Message || body.message)) || 'HTTP ' + status;
}

export function token() {
  const bytes = new Uint8Array(16);
  globalThis.crypto.getRandomValues(bytes);
  return 'console-' + Array.from(bytes, b => b.toString(16).padStart(2, '0')).join('');
}

// One rest-json call. All Amazon Chime SDK models sign as chime; the path
// selects the model. A 201 or 204 with an empty body is an empty answer.
export async function chimeCall(request, region, method, path, {input, bearer, signal} = {}) {
  const headers = {'X-Simulator-Service': 'chime', 'X-Simulator-Region': region};
  if (input !== undefined) headers['Content-Type'] = 'application/json';
  if (bearer) headers['x-amz-chime-bearer'] = bearer;
  const response = await request(path, {method, signal, redirect: 'error', headers, ...(input !== undefined && {body: JSON.stringify(input)})});
  const body = readBody(await response.text());
  if (!response.ok || body.unreadable) throw Error(errorMessage(response.status, body));
  return body;
}

// Follows every NextToken a list returns; the first page carries no token.
export async function listAll(request, region, path, member, {bearer, signal} = {}) {
  const items = [];
  let next;
  for (let page = 0; page < maxPages; page++) {
    const separator = path.includes('?') ? '&' : '?';
    const output = await chimeCall(request, region, 'GET', next ? path + separator + 'next-token=' + encodeURIComponent(next) : path, {bearer, signal});
    const list = output[member];
    if (!Array.isArray(list)) throw Error('Unexpected list response.');
    items.push(...list);
    next = output.NextToken;
    if (!next) return items;
  }
  throw Error('The list did not finish within ' + maxPages + ' pages.');
}

const esc = encodeURIComponent;

class View {
  constructor(request, region, notify, state) {
    this.request = request;
    this.region = region;
    this.notify = notify ?? (() => {});
    this.state = state;
    this.loads = {};
    this.disposed = false;
  }

  set(patch) {
    this.state = {...this.state, ...patch};
    if (!this.disposed) this.notify(this.state);
  }

  dispose() {
    this.disposed = true;
    for (const controller of Object.values(this.loads)) controller?.abort();
  }

  // Starts a load in slot, aborting the previous one; the answer is kept only
  // if it is still the current load of that slot and still for key.
  async load(slot, key, run, apply, fail) {
    this.loads[slot]?.abort();
    const controller = new AbortController();
    this.loads[slot] = controller;
    try {
      const value = await run(controller.signal);
      if (this.loads[slot] === controller && key()) apply(value);
    } catch (error) {
      if (this.loads[slot] === controller && key()) fail(error.message);
    }
  }
}

// Meetings: the API lists no meetings, so the panel opens one by its ID (or
// the one it just created) and lists that meeting's attendees.
export class MeetingView extends View {
  constructor(request, region, notify) {
    super(request, region, notify, {meetingId: null, meeting: null, meetingError: null, attendees: null, attendeeError: null,
      writing: false, writeError: null, notice: null});
  }

  open(id) {
    this.set({meetingId: id, meeting: null, meetingError: null, attendees: null, attendeeError: null, writeError: null, notice: null});
    const same = () => this.state.meetingId === id;
    return Promise.all([
      this.load('meeting', same, signal => chimeCall(this.request, this.region, 'GET', '/meetings/' + esc(id), {signal}),
        output => this.set({meeting: output.Meeting ?? null}), message => this.set({meetingError: message})),
      this.reloadAttendees()]);
  }

  reloadAttendees() {
    const id = this.state.meetingId;
    if (!id) return Promise.resolve();
    const same = () => this.state.meetingId === id;
    return this.load('attendees', same, signal => listAll(this.request, this.region, '/meetings/' + esc(id) + '/attendees', 'Attendees', {signal}),
      attendees => this.set({attendees, attendeeError: null}), message => this.set({attendees: [], attendeeError: message}));
  }

  async write(run, after) {
    const id = this.state.meetingId;
    this.set({writing: true, writeError: null, notice: null});
    try {
      const output = await run(id);
      if (this.disposed) return;
      await after(output, id);
    } catch (error) {
      if (!this.disposed && this.state.meetingId === id) this.set({writeError: error.message});
    } finally {
      this.set({writing: false});
    }
  }

  create(externalId, mediaRegion) {
    if (!validExternal(externalId) || !mediaRegions.includes(mediaRegion)) return Promise.resolve(this.set({writeError: 'Invalid meeting input.'}));
    return this.write(() => chimeCall(this.request, this.region, 'POST', '/meetings', {input: {ClientRequestToken: token(), ExternalMeetingId: externalId, MediaRegion: mediaRegion}}),
      output => this.open(output.Meeting.MeetingId).then(() => this.set({notice: 'created'})));
  }

  addAttendee(externalUserId) {
    if (!validExternal(externalUserId)) return Promise.resolve(this.set({writeError: 'Invalid external user ID.'}));
    return this.write(id => chimeCall(this.request, this.region, 'POST', '/meetings/' + esc(id) + '/attendees', {input: {ExternalUserId: externalUserId}}),
      (_, id) => this.state.meetingId === id && this.reloadAttendees());
  }

  removeAttendee(attendeeId) {
    return this.write(id => chimeCall(this.request, this.region, 'DELETE', '/meetings/' + esc(id) + '/attendees/' + esc(attendeeId)),
      (_, id) => this.state.meetingId === id && this.reloadAttendees());
  }

  deleteMeeting() {
    return this.write(id => chimeCall(this.request, this.region, 'DELETE', '/meetings/' + esc(id)),
      (_, id) => this.state.meetingId === id && this.set({meetingId: null, meeting: null, attendees: null, notice: 'deleted'}));
  }
}

// Channels of one app instance, seen as one AppInstanceUser (the bearer).
export class ChannelView extends View {
  constructor(request, region, notify) {
    super(request, region, notify, {instance: '', bearer: '', channels: null, channelError: null, channelArn: null,
      members: null, memberError: null, writing: false, writeError: null});
  }

  scope(instance, bearer) {
    this.loads.members?.abort();
    this.set({instance, bearer, channels: null, channelError: null, channelArn: null, members: null, memberError: null, writeError: null});
    return this.reloadChannels();
  }

  reloadChannels() {
    const {instance, bearer} = this.state;
    if (!validArn(instance) || !validArn(bearer)) return Promise.resolve();
    const same = () => this.state.instance === instance && this.state.bearer === bearer;
    return this.load('channels', same, signal => listAll(this.request, this.region, '/channels?app-instance-arn=' + esc(instance), 'Channels', {bearer, signal}),
      channels => this.set({channels, channelError: null}), message => this.set({channels: [], channelError: message}));
  }

  select(channelArn) {
    this.set({channelArn, members: null, memberError: null, writeError: null});
    return this.reloadMembers();
  }

  reloadMembers() {
    const {channelArn, bearer} = this.state;
    if (!channelArn) return Promise.resolve();
    const same = () => this.state.channelArn === channelArn && this.state.bearer === bearer;
    return this.load('members', same, signal => listAll(this.request, this.region, '/channels/' + esc(channelArn) + '/memberships', 'ChannelMemberships', {bearer, signal}),
      members => this.set({members, memberError: null}), message => this.set({members: [], memberError: message}));
  }

  async write(run, after) {
    const {channelArn, bearer, instance} = this.state;
    this.set({writing: true, writeError: null});
    try {
      await run({channelArn, bearer, instance});
      if (!this.disposed && this.state.bearer === bearer && this.state.instance === instance) await after(channelArn);
    } catch (error) {
      if (!this.disposed && this.state.bearer === bearer && this.state.instance === instance) this.set({writeError: error.message});
    } finally {
      this.set({writing: false});
    }
  }

  createChannel(name, mode, privacy) {
    if (!validName(name)) return Promise.resolve(this.set({writeError: 'Invalid channel name.'}));
    return this.write(({bearer, instance}) => chimeCall(this.request, this.region, 'POST', '/channels',
      {bearer, input: {AppInstanceArn: instance, Name: name, Mode: mode, Privacy: privacy, ClientRequestToken: token()}}), () => this.reloadChannels());
  }

  deleteChannel() {
    return this.write(({channelArn, bearer}) => chimeCall(this.request, this.region, 'DELETE', '/channels/' + esc(channelArn), {bearer}),
      channelArn => {
        if (this.state.channelArn === channelArn) this.set({channelArn: null, members: null});
        return this.reloadChannels();
      });
  }

  addMember(memberArn) {
    if (!validArn(memberArn)) return Promise.resolve(this.set({writeError: 'Invalid member ARN.'}));
    return this.write(({channelArn, bearer}) => chimeCall(this.request, this.region, 'POST', '/channels/' + esc(channelArn) + '/memberships',
      {bearer, input: {MemberArn: memberArn, Type: 'DEFAULT'}}), channelArn => this.state.channelArn === channelArn && this.reloadMembers());
  }

  removeMember(memberArn) {
    return this.write(({channelArn, bearer}) => chimeCall(this.request, this.region, 'DELETE', '/channels/' + esc(channelArn) + '/memberships/' + esc(memberArn), {bearer}),
      channelArn => this.state.channelArn === channelArn && this.reloadMembers());
  }
}
