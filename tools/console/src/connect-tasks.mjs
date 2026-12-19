// Amazon Connect flows and task contacts. The panel lists instances and the
// flows of the selected instance (following every NextToken), creates a flow
// from Flow language JSON, starts a task contact on a flow, describes the
// contact and stops it. Contacts have no list operation in the simulator, so
// the panel describes the contacts it started or the ID entered.
export const connectOperations = ['ListInstances', 'ListContactFlows', 'CreateContactFlow', 'StartTaskContact', 'DescribeContact', 'StopContact'];
const maxPages = 200;
const attributeKey = /^[A-Za-z0-9_-]+$/;

export const sampleFlow = JSON.stringify({
  Version: '2019-10-30', StartAction: 'set',
  Actions: [
    {Identifier: 'set', Type: 'UpdateContactAttributes', Parameters: {Attributes: {routed: 'yes'}, TargetContact: 'Current'}, Transitions: {NextAction: 'bye'}},
    {Identifier: 'bye', Type: 'DisconnectParticipant', Transitions: {}}
  ]
}, null, 2);

export function connectPanel(service) {
  return service?.model === 'connect' && connectOperations.every(operation => service.operations?.includes(operation));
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

// A refused flow carries its problems beside the message.
export function errorMessage(status, body) {
  const message = (body && !body.unreadable && (body.message || body.Message)) || 'HTTP ' + status;
  const problems = Array.isArray(body?.problems) ? body.problems.map(problem => problem?.message).filter(Boolean) : [];
  return problems.length ? message + ' ' + problems.join(' ') : message;
}

export async function connectCall(request, region, method, path, input, signal) {
  const response = await request(path, {method, signal, redirect: 'error', body: input === undefined ? undefined : JSON.stringify(input),
    headers: {'Content-Type': 'application/json', 'X-Simulator-Service': 'connect', 'X-Simulator-Region': region}});
  const body = readBody(await response.text());
  if (!response.ok || body.unreadable) throw Error(errorMessage(response.status, body));
  return body;
}

// Follows every NextToken of one list operation; the first page has no token.
export async function connectPages(request, region, path, member, signal) {
  const items = [];
  let token;
  for (let page = 0; page < maxPages; page++) {
    const output = await connectCall(request, region, 'GET', path + (token ? '?nextToken=' + encodeURIComponent(token) : ''), undefined, signal);
    const list = output[member];
    if (!Array.isArray(list)) throw Error('Unexpected ' + member + ' response.');
    items.push(...list);
    token = output.NextToken;
    if (!token) return items;
  }
  throw Error('The list did not finish within ' + maxPages + ' pages.');
}

// Parses key=value lines into contact attributes with the documented key rule.
export function parseAttributes(text) {
  const attributes = {};
  for (const raw of String(text ?? '').split('\n')) {
    const line = raw.trim();
    if (!line) continue;
    const at = line.indexOf('=');
    const key = at < 0 ? line : line.slice(0, at);
    if (!attributeKey.test(key)) throw Error('Attribute keys may contain only letters, digits, dash and underscore: ' + key);
    attributes[key] = at < 0 ? '' : line.slice(at + 1);
  }
  return attributes;
}

export function formatTime(seconds) {
  return typeof seconds === 'number' ? new Date(seconds * 1000).toISOString() : '-';
}

const segment = value => encodeURIComponent(value);

// The panel state. The instance list, the flow list, the flow form, the task
// form and the contact detail each keep their own error. Changing the instance
// aborts the flow and contact loads of the previous instance and drops their
// answers; a write answer for a previous instance is not shown.
export class ConnectTasksView {
  constructor(request, region, notify) {
    this.request = request;
    this.region = region;
    this.notify = notify ?? (() => {});
    this.state = {instances: null, instancesError: null, instanceId: null, flows: null, flowsError: null,
      creating: false, created: null, createError: null, starting: false, startError: null,
      contactId: null, contact: null, contactError: null, stopping: false, stopError: null};
    this.lists = null;
    this.flowLoad = null;
    this.describeLoad = null;
    this.disposed = false;
  }

  set(patch) {
    this.state = {...this.state, ...patch};
    if (!this.disposed) this.notify(this.state);
  }

  dispose() {
    this.disposed = true;
    this.lists?.abort();
    this.flowLoad?.abort();
    this.describeLoad?.abort();
  }

  async load() {
    this.lists?.abort();
    const controller = new AbortController();
    this.lists = controller;
    this.set({instances: null, instancesError: null});
    try {
      const instances = await connectPages(this.request, this.region, '/instance', 'InstanceSummaryList', controller.signal);
      if (this.lists === controller) this.set({instances});
    } catch (error) {
      if (this.lists === controller) this.set({instances: [], instancesError: error.message});
    }
  }

  selectInstance(instanceId) {
    if (instanceId === this.state.instanceId) return Promise.resolve();
    this.describeLoad?.abort();
    this.describeLoad = null;
    this.set({instanceId, flows: null, flowsError: null, created: null, createError: null, startError: null,
      contactId: null, contact: null, contactError: null, stopError: null});
    return this.loadFlows();
  }

  async loadFlows() {
    this.flowLoad?.abort();
    const controller = new AbortController();
    this.flowLoad = controller;
    const instanceId = this.state.instanceId;
    this.set({flows: null, flowsError: null});
    try {
      const flows = await connectPages(this.request, this.region, '/contact-flows-summary/' + segment(instanceId), 'ContactFlowSummaryList', controller.signal);
      if (this.flowLoad === controller && this.state.instanceId === instanceId) this.set({flows});
    } catch (error) {
      if (this.flowLoad === controller && this.state.instanceId === instanceId) this.set({flows: [], flowsError: error.message});
    }
  }

  async createFlow({name, content}) {
    const instanceId = this.state.instanceId;
    this.set({creating: true, created: null, createError: null});
    try {
      const output = await connectCall(this.request, this.region, 'PUT', '/contact-flows/' + segment(instanceId), {Name: name, Type: 'CONTACT_FLOW', Content: content});
      if (this.disposed || this.state.instanceId !== instanceId) return;
      this.set({created: output.ContactFlowId});
      await this.loadFlows();
    } catch (error) {
      if (this.state.instanceId === instanceId) this.set({createError: error.message});
    } finally {
      this.set({creating: false});
    }
  }

  async start({flowId, name, attributes}) {
    const instanceId = this.state.instanceId;
    this.set({starting: true, startError: null});
    try {
      const input = {InstanceId: instanceId, ContactFlowId: flowId, Name: name, Attributes: parseAttributes(attributes)};
      const output = await connectCall(this.request, this.region, 'PUT', '/contact/task', input);
      if (this.disposed || this.state.instanceId !== instanceId) return;
      await this.describe(output.ContactId);
    } catch (error) {
      if (this.state.instanceId === instanceId) this.set({startError: error.message});
    } finally {
      this.set({starting: false});
    }
  }

  async describe(contactId) {
    this.describeLoad?.abort();
    const controller = new AbortController();
    this.describeLoad = controller;
    const instanceId = this.state.instanceId;
    this.set({contactId, contact: null, contactError: null, stopError: null});
    try {
      const output = await connectCall(this.request, this.region, 'GET', '/contacts/' + segment(instanceId) + '/' + segment(contactId), undefined, controller.signal);
      if (this.describeLoad === controller && this.state.instanceId === instanceId && this.state.contactId === contactId) this.set({contact: output.Contact ?? null});
    } catch (error) {
      if (this.describeLoad === controller && this.state.instanceId === instanceId && this.state.contactId === contactId) this.set({contactError: error.message});
    }
  }

  // StopContact answers 200 with an empty body; the contact is read again.
  async stop() {
    const {instanceId, contactId} = this.state;
    this.set({stopping: true, stopError: null});
    try {
      await connectCall(this.request, this.region, 'POST', '/contact/stop', {InstanceId: instanceId, ContactId: contactId});
      if (this.disposed || this.state.instanceId !== instanceId || this.state.contactId !== contactId) return;
      await this.describe(contactId);
    } catch (error) {
      if (this.state.instanceId === instanceId && this.state.contactId === contactId) this.set({stopError: error.message});
    } finally {
      this.set({stopping: false});
    }
  }
}
