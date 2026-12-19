// AWS End User Messaging Push (the pinpoint API): projects, the GCM (FCM) and
// APNs channels, SendMessages to device addresses and the operator's local
// delivery records. No device is contacted: a SUCCESSFUL result means delivery
// to the simulator's local sink.
export const pushOperations = ['GetApps', 'UpdateGcmChannel', 'GetGcmChannel', 'DeleteGcmChannel', 'UpdateApnsChannel', 'GetApnsChannel', 'DeleteApnsChannel', 'SendMessages'];
export const pushPlatforms = ['GCM', 'APNS'];
const maxPages = 200;

export function pushPanel(service) {
  return service?.model === 'pinpoint' && pushOperations.every(operation => service.operations?.includes(operation));
}

function headers(region, json) {
  const out = {'X-Simulator-Service': 'mobiletargeting', 'X-Simulator-Region': region};
  if (json) out['Content-Type'] = 'application/json';
  return out;
}

export function notFound(error) {
  return error?.code === 'NotFoundException' || /^404:/.test(String(error?.message));
}

async function readJSON(response) {
  const text = await response.text();
  if (!text.trim()) return {};
  const body = JSON.parse(text);
  if (!body || typeof body !== 'object' || Array.isArray(body)) throw Error('Unexpected response.');
  return body;
}

// Lists every project of the Region, following each NextToken.
export async function pushApps(request, region, signal) {
  const items = [];
  let token;
  for (let page = 0; page < maxPages; page++) {
    const query = token ? '?token=' + encodeURIComponent(token) : '';
    const body = await readJSON(await request('/v1/apps' + query, {signal, headers: headers(region)}));
    const list = body.Item;
    if (!Array.isArray(list)) throw Error('Unexpected GetApps response.');
    items.push(...list);
    token = body.NextToken;
    if (!token) return items;
  }
  throw Error('GetApps did not finish within ' + maxPages + ' pages.');
}

function channelPath(app, platform) {
  return '/v1/apps/' + encodeURIComponent(app) + '/channels/' + (platform === 'GCM' ? 'gcm' : 'apns');
}

export function sinkPath(region, app) {
  return '/_simulator/v1/push/sink/' + encodeURIComponent(region) + '/' + encodeURIComponent(app) + '/messages';
}

// A channel that was never configured answers 404; that is "not configured".
export async function pushChannel(request, region, app, platform, signal) {
  try {
    return await readJSON(await request(channelPath(app, platform), {signal, headers: headers(region)}));
  } catch (error) {
    if (notFound(error)) return null;
    throw error;
  }
}

// The channel request: credentials go only into this request and are never
// read back. Empty fields are left out.
export function channelInput(platform, form) {
  const input = {Enabled: !!form.enabled};
  const fields = platform === 'GCM' ? ['ApiKey', 'ServiceJson'] : ['Certificate', 'PrivateKey', 'TokenKey', 'TokenKeyId', 'TeamId', 'BundleId'];
  for (const name of fields) if (form[name]) input[name] = form[name];
  if (form.method) input.DefaultAuthenticationMethod = form.method;
  return input;
}

export function sendInput(form) {
  const addresses = String(form.addresses ?? '').split('\n').map(line => line.trim()).filter(Boolean);
  if (addresses.length === 0) throw Error('Enter at least one device address.');
  if (addresses.length > 100) throw Error('A message can go to at most 100 addresses.');
  if (!pushPlatforms.includes(form.channel)) throw Error('Choose GCM or APNS.');
  const message = {};
  if (form.title) message.Title = form.title;
  if (form.body) message.Body = form.body;
  return {MessageConfiguration: {DefaultPushNotificationMessage: message},
    Addresses: Object.fromEntries(addresses.map(address => [address, {ChannelType: form.channel}]))};
}

// The panel state. The project list, each project's channels, the delivery
// records, a channel save and a send each keep their own error. Selecting
// another project aborts the reads of the previous one and drops any answer
// that still arrives for it; a write captures its project and reports only
// while that project is still selected.
export class PushView {
  constructor(request, region, notify) {
    this.request = request;
    this.region = region;
    this.notify = notify ?? (() => {});
    this.state = {apps: null, appsError: null, app: null, channels: {}, channelsError: null, records: null, recordsError: null,
      saving: false, saveError: null, saved: null, sending: false, sendError: null, sent: null, clearing: false};
    this.reads = new Set();
    this.disposed = false;
  }

  set(patch) {
    this.state = {...this.state, ...patch};
    if (!this.disposed) this.notify(this.state);
  }

  dispose() {
    this.disposed = true;
    for (const c of this.reads) c.abort();
  }

  track() {
    const controller = new AbortController();
    this.reads.add(controller);
    return controller;
  }

  async loadApps() {
    const controller = this.track();
    this.set({apps: null, appsError: null});
    try {
      const apps = await pushApps(this.request, this.region, controller.signal);
      if (!controller.signal.aborted) this.set({apps});
    } catch (error) {
      if (!controller.signal.aborted) this.set({apps: [], appsError: error.message});
    } finally {
      this.reads.delete(controller);
    }
  }

  selectApp(app) {
    for (const c of this.reads) c.abort();
    this.reads.clear();
    this.set({app, channels: {}, channelsError: null, records: null, recordsError: null, saveError: null, saved: null, sendError: null, sent: null});
    return Promise.all([this.loadChannels(app), this.loadRecords(app)]);
  }

  async loadChannels(app) {
    const controller = this.track();
    try {
      const [GCM, APNS] = await Promise.all(pushPlatforms.map(platform => pushChannel(this.request, this.region, app, platform, controller.signal)));
      if (!controller.signal.aborted && this.state.app === app) this.set({channels: {GCM, APNS}, channelsError: null});
    } catch (error) {
      if (!controller.signal.aborted && this.state.app === app) this.set({channels: {}, channelsError: error.message});
    } finally {
      this.reads.delete(controller);
    }
  }

  async loadRecords(app) {
    const controller = this.track();
    this.set({records: null, recordsError: null});
    try {
      const body = await readJSON(await this.request(sinkPath(this.region, app), {signal: controller.signal}));
      if (!Array.isArray(body.messages)) throw Error('Unexpected local delivery records.');
      if (!controller.signal.aborted && this.state.app === app) this.set({records: body.messages});
    } catch (error) {
      if (!controller.signal.aborted && this.state.app === app) this.set({records: [], recordsError: error.message});
    } finally {
      this.reads.delete(controller);
    }
  }

  async write(kind, app, perform) {
    const busy = kind === 'save' ? 'saving' : kind === 'send' ? 'sending' : 'clearing';
    const errorKey = kind === 'save' ? 'saveError' : kind === 'send' ? 'sendError' : 'recordsError';
    this.set({[busy]: true, [errorKey]: null, ...(kind === 'save' ? {saved: null} : kind === 'send' ? {sent: null} : {})});
    try {
      const result = await perform();
      if (this.disposed || this.state.app !== app) return;
      return result;
    } catch (error) {
      if (!this.disposed && this.state.app === app) this.set({[errorKey]: error.message});
    } finally {
      this.set({[busy]: false});
    }
  }

  async saveChannel(platform, form) {
    const app = this.state.app;
    if (!app) return;
    const result = await this.write('save', app, async () => {
      const response = await this.request(channelPath(app, platform), {method: 'PUT', headers: headers(this.region, true), body: JSON.stringify(channelInput(platform, form))});
      return readJSON(response);
    });
    if (result) {
      this.set({saved: platform});
      await this.loadChannels(app);
    }
  }

  async deleteChannel(platform) {
    const app = this.state.app;
    if (!app) return;
    const result = await this.write('save', app, async () => readJSON(await this.request(channelPath(app, platform), {method: 'DELETE', headers: headers(this.region)})));
    if (result) await this.loadChannels(app);
  }

  async send(form) {
    const app = this.state.app;
    if (!app) return;
    const result = await this.write('send', app, async () => {
      const body = await readJSON(await this.request('/v1/apps/' + encodeURIComponent(app) + '/messages', {method: 'POST', headers: headers(this.region, true), body: JSON.stringify(sendInput(form))}));
      if (!body.Result || typeof body.Result !== 'object') throw Error('Unexpected SendMessages response.');
      return body.Result;
    });
    if (result) {
      this.set({sent: result});
      await this.loadRecords(app);
    }
  }

  async clearRecords() {
    const app = this.state.app;
    if (!app) return;
    const done = await this.write('clear', app, async () => {
      const response = await this.request(sinkPath(this.region, app), {method: 'DELETE'});
      if (response.status !== 204) throw Error('Missing removal acknowledgement.');
      return true;
    });
    if (done) await this.loadRecords(app);
  }
}
