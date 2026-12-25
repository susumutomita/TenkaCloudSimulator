// AWS Elemental MediaLive channel schedules (rest-json). The panel lists the
// Region's channels, and the schedule and the alerts of the selected channel
// (following every nextToken), adds an input switch at a fixed time, deletes
// actions, and starts and stops the channel.

export const scheduleOperations = ['ListChannels', 'DescribeSchedule', 'BatchUpdateSchedule', 'DeleteSchedule', 'StartChannel', 'StopChannel', 'ListAlerts'];
const maxPages = 200;

export function schedulePanel(service) {
  return service?.model === 'medialive' && scheduleOperations.every(operation => service.operations?.includes(operation));
}

export function readBody(text) {
  if (!text || !text.trim()) return {};
  try {
    const body = JSON.parse(text);
    return body && typeof body === 'object' && !Array.isArray(body) ? body : {unreadable: true};
  } catch {
    return {unreadable: true};
  }
}

export function errorMessage(status, body, type) {
  const code = (type || '').split(':')[0];
  const message = body && !body.unreadable && (body.message || body.Message);
  const detail = Array.isArray(body?.validationErrors) && body.validationErrors.length
    ? ' (' + body.validationErrors.map(item => item.elementPath + ': ' + item.errorMessage).join('; ') + ')' : '';
  return (code ? code + ': ' : '') + (message || 'HTTP ' + status) + detail;
}

export async function liveCall(request, region, method, path, body, signal) {
  const init = {method, signal, redirect: 'error', headers: {'X-Simulator-Service': 'medialive', 'X-Simulator-Region': region}};
  if (body !== undefined) {
    init.body = JSON.stringify(body);
    init.headers['Content-Type'] = 'application/json';
  }
  let response;
  try {
    response = await request(path, init);
  } catch (error) {
    // The console's request rejects a non-2xx answer with "status: body";
    // show the service's message and validation errors instead of raw JSON.
    const raw = /^(\d{3}): (\{[\s\S]*\})$/.exec(error?.message ?? '');
    if (raw && !readBody(raw[2]).unreadable) throw Error(errorMessage(Number(raw[1]), readBody(raw[2]), error.code));
    throw error;
  }
  const parsed = readBody(await response.text());
  if (!response.ok || parsed.unreadable) throw Error(errorMessage(response.status, parsed, response.headers?.get?.('x-amzn-errortype')));
  return parsed;
}

// Follows every nextToken of a list operation.
async function listAll(request, region, path, member, signal) {
  const items = [];
  let token;
  for (let page = 0; page < maxPages; page++) {
    const query = token ? (path.includes('?') ? '&' : '?') + 'nextToken=' + encodeURIComponent(token) : '';
    const output = await liveCall(request, region, 'GET', path + query, undefined, signal);
    if (!Array.isArray(output[member])) throw Error('Unexpected response: ' + member + ' is missing.');
    items.push(...output[member]);
    token = output.nextToken;
    if (!token) return items;
  }
  throw Error('The list did not finish within ' + maxPages + ' pages.');
}

export function listChannels(request, region, signal) {
  return listAll(request, region, '/prod/channels', 'channels', signal);
}

export function describeSchedule(request, region, channel, signal) {
  return listAll(request, region, '/prod/channels/' + encodeURIComponent(channel) + '/schedule', 'scheduleActions', signal);
}

// The alerts say why a channel did not start.
export function listAlerts(request, region, channel, signal) {
  return listAll(request, region, '/prod/channels/' + encodeURIComponent(channel) + '/alerts', 'alerts', signal);
}

// What is shown of a channel: the state that holds its rows, the one that
// holds its error, and the list operation.
const channelLists = [['actions', 'scheduleError', describeSchedule], ['alerts', 'alertError', listAlerts]];

// The documented fixed start time format, yyyy-mm-ddThh:mm:ss.nnnZ.
export const validTime = text => /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}Z$/.test(text) && !Number.isNaN(Date.parse(text));
export const validName = text => typeof text === 'string' && text.length > 0 && !/[\u0000-\u001f\u007f]/.test(text);

export function switchAction(name, time, attachment) {
  return {actionName: name, scheduleActionStartSettings: {fixedModeScheduleActionStartSettings: {time}},
    scheduleActionSettings: {inputSwitchSettings: {inputAttachmentNameReference: attachment}}};
}

// startText and kindText describe an action for the table.
export function startText(action) {
  const start = action?.scheduleActionStartSettings ?? {};
  if (start.fixedModeScheduleActionStartSettings) return start.fixedModeScheduleActionStartSettings.time;
  if (start.followModeScheduleActionStartSettings) return 'after ' + start.followModeScheduleActionStartSettings.referenceActionName + ' (' + start.followModeScheduleActionStartSettings.followPoint + ')';
  if (start.immediateModeScheduleActionStartSettings) return 'immediate';
  return '-';
}

export function kindText(action) {
  const settings = action?.scheduleActionSettings ?? {};
  if (settings.inputSwitchSettings) return 'input switch to ' + settings.inputSwitchSettings.inputAttachmentNameReference;
  return Object.keys(settings)[0] ?? '-';
}

// The panel state. The channel list, the schedule, the alerts and each write
// keep their own error. Changing the channel aborts what is loading for the
// previous channel and drops its answer; a write's answer is shown only while
// the channel it was sent for is still selected.
export class ScheduleView {
  constructor(request, region, notify) {
    this.request = request;
    this.region = region;
    this.notify = notify ?? (() => {});
    this.state = {channels: null, listError: null, channel: null, actions: null, scheduleError: null, alerts: null, alertError: null, busy: false, writeError: null, message: null};
    this.list = null;
    this.reads = {};
    this.disposed = false;
  }

  set(patch) {
    this.state = {...this.state, ...patch};
    if (!this.disposed) this.notify(this.state);
  }

  dispose() {
    this.disposed = true;
    this.list?.abort();
    for (const controller of Object.values(this.reads)) controller.abort();
  }

  attachments() {
    const channel = this.state.channels?.find(item => item.id === this.state.channel);
    return (channel?.inputAttachments ?? []).map(item => item.inputAttachmentName).filter(Boolean);
  }

  // load reads the channels, and what the selected channel shows with its state.
  load() {
    return Promise.all([this.loadChannels(), this.state.channel && this.show('alerts', this.state.channel)]);
  }

  async loadChannels() {
    this.list?.abort();
    const controller = new AbortController();
    this.list = controller;
    this.set({listError: null}); // the rows stay, and with them the focus on a button of the channel
    try {
      const channels = await listChannels(this.request, this.region, controller.signal);
      if (this.list === controller) this.set({channels});
    } catch (error) {
      if (this.list === controller) this.set({channels: [], listError: error.message});
    }
  }

  select(channel) {
    this.set({channel, writeError: null, message: null});
    return Promise.all(channelLists.map(([rows]) => this.show(rows, channel)));
  }

  async show(name, channel) {
    const [rows, failure, list] = channelLists.find(([rows]) => rows === name);
    this.reads[rows]?.abort();
    const controller = new AbortController();
    this.reads[rows] = controller;
    this.set({[rows]: null, [failure]: null});
    try {
      const items = await list(this.request, this.region, channel, controller.signal);
      if (this.reads[rows] === controller && this.state.channel === channel) this.set({[rows]: items});
    } catch (error) {
      if (this.reads[rows] === controller && this.state.channel === channel) this.set({[rows]: [], [failure]: error.message});
    }
  }

  async write(method, body, message) {
    const channel = this.state.channel;
    if (!channel) return;
    this.set({busy: true, writeError: null, message: null});
    try {
      await liveCall(this.request, this.region, method, '/prod/channels/' + encodeURIComponent(channel) + '/schedule', body);
      if (this.disposed || this.state.channel !== channel) return;
      this.set({message});
      await this.show('actions', channel);
    } catch (error) {
      if (this.state.channel === channel) this.set({writeError: error.message});
    } finally {
      this.set({busy: false});
    }
  }

  // run starts or stops the selected channel and reads the new states.
  async run(verb) {
    const channel = this.state.channel;
    if (!channel) return;
    this.set({busy: true, writeError: null, message: null});
    try {
      await liveCall(this.request, this.region, 'POST', '/prod/channels/' + encodeURIComponent(channel) + '/' + verb);
      await this.load();
    } catch (error) {
      if (this.state.channel === channel) this.set({writeError: error.message});
    } finally {
      this.set({busy: false});
    }
  }

  addSwitch(name, time, attachment) {
    if (!validName(name) || !validTime(time) || !attachment) return Promise.resolve();
    return this.write('PUT', {creates: {scheduleActions: [switchAction(name, time, attachment)]}}, 'Added ' + name);
  }

  deleteActions(names) {
    if (!names.length) return Promise.resolve();
    return this.write('PUT', {deletes: {actionNames: names}}, 'Deleted ' + names.join(', '));
  }

  clear() {
    return this.write('DELETE', undefined, 'Deleted the schedule');
  }
}
