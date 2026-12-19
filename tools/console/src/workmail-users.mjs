// Native Amazon WorkMail user and mailbox calls for the console panel.
// The users of an organization are served by native handlers, which the
// generic catalog tables do not call, so this panel lists them itself and
// follows every NextToken. A mailbox is metadata only: no mail is stored, so
// its size is always 0 MB.
export const workMailTarget = 'WorkMailService';
export const workMailOperations = ['CreateUser', 'DescribeUser', 'ListUsers', 'DeleteUser', 'RegisterToWorkMail', 'DeregisterFromWorkMail',
  'GetMailboxDetails', 'UpdateMailboxQuota'];
const organization = /^m-[0-9a-f]{32}$/;
const userName = /^[\w\-.]+(@[a-zA-Z0-9.\-]+\.[a-zA-Z0-9-]{2,})?$/;
const email = /^[a-zA-Z0-9._%+-]{1,64}@[a-zA-Z0-9.-]+\.[a-zA-Z-]{2,}$/;
const maxPages = 200;
export const maxQuota = 51200;

export function workMailPanel(service) {
  return service?.model === 'workmail' && workMailOperations.every(operation => service.operations?.includes(operation));
}

export function validOrganization(value) { return organization.test(String(value ?? '').trim()); }
export function validUserName(value) { const text = String(value ?? ''); return text.length >= 1 && text.length <= 64 && userName.test(text); }
export function validEmail(value) { const text = String(value ?? ''); return text.length <= 254 && email.test(text); }
export function validDisplayName(value) { const text = String(value ?? ''); return text.trim() !== '' && text.length <= 256 && !/[\u0000-\u001f\u007f]/.test(text); }
export function validQuota(value) { const text = String(value ?? '').trim(); return /^[0-9]+$/.test(text) && Number(text) >= 1 && Number(text) <= maxQuota; }

export function readBody(text) {
  if (!text || !text.trim()) return {};
  try {
    const body = JSON.parse(text);
    return body && typeof body === 'object' && !Array.isArray(body) ? body : {unreadable: true};
  } catch {
    return {unreadable: true};
  }
}

// The console's request helper throws "<status>: <body>" for an error reply.
// Show the status and the service's message, never the raw JSON.
export function readableError(error) {
  const text = String(error?.message ?? error);
  const match = /^([^:]+): (\{[\s\S]*\})$/.exec(text);
  if (!match) return text;
  try {
    const body = JSON.parse(match[2]);
    const message = body.message ?? body.Message;
    return typeof message === 'string' ? match[1] + ': ' + message : text;
  } catch {
    return text;
  }
}

export async function workMailCall(request, region, operation, input, signal) {
  const response = await request('/', {method: 'POST', signal, redirect: 'error', body: JSON.stringify(input ?? {}),
    headers: {'Content-Type': 'application/x-amz-json-1.1', 'X-Amz-Target': workMailTarget + '.' + operation,
      'X-Simulator-Service': 'workmail', 'X-Simulator-Region': region}});
  const body = readBody(await response.text());
  if (!response.ok || body.unreadable) throw Error((body.message || body.Message) ? response.status + ': ' + (body.message || body.Message) : 'HTTP ' + response.status);
  return body;
}

// Lists every user of the organization. The first request carries no token;
// each later one carries the NextToken of the page before it.
export async function workMailUsers(request, region, org, signal) {
  const users = [];
  let token;
  for (let page = 0; page < maxPages; page++) {
    const output = await workMailCall(request, region, 'ListUsers', token ? {OrganizationId: org, NextToken: token} : {OrganizationId: org}, signal);
    if (!Array.isArray(output.Users)) throw Error('Unexpected ListUsers response.');
    users.push(...output.Users);
    token = output.NextToken;
    if (!token) return users;
  }
  throw Error('ListUsers did not finish within ' + maxPages + ' pages.');
}

export function formatTime(seconds) {
  return typeof seconds === 'number' ? new Date(seconds * 1000).toISOString() : '-';
}

// The panel state. The user list, the selected user's mailbox and the last
// change each keep their own error. Loading another organization aborts the
// list of the previous one; selecting another user aborts the mailbox load of
// the previous one; an answer for an earlier selection is dropped. A change
// is sent for the user selected when it started, and while it runs the
// selection cannot move.
export class WorkMailUsersView {
  constructor(request, region, notify) {
    this.request = request;
    this.region = region;
    this.notify = notify ?? (() => {});
    this.state = {org: '', users: null, usersError: null, userId: null, mailbox: null, mailboxError: null,
      changing: false, changeError: null, changed: null};
    this.listing = null;
    this.reading = null;
    this.disposed = false;
  }

  set(patch) {
    this.state = {...this.state, ...patch};
    if (!this.disposed) this.notify(this.state);
  }

  dispose() {
    this.disposed = true;
    this.listing?.abort();
    this.reading?.abort();
  }

  async load(org) {
    if (this.state.changing) return;
    const value = String(org ?? '').trim();
    this.listing?.abort();
    this.reading?.abort();
    this.listing = this.reading = null;
    this.set({org: value, users: null, usersError: null, userId: null, mailbox: null, mailboxError: null, changeError: null, changed: null});
    if (!validOrganization(value)) return;
    const controller = new AbortController();
    this.listing = controller;
    try {
      const users = await workMailUsers(this.request, this.region, value, controller.signal);
      if (this.listing === controller) this.set({users});
    } catch (error) {
      if (this.listing === controller) this.set({users: null, usersError: readableError(error)});
    }
  }

  async select(userId) {
    if (this.state.changing || !this.state.users?.some(user => user.Id === userId)) return;
    this.reading?.abort();
    this.reading = null;
    const user = this.state.users.find(item => item.Id === userId);
    this.set({userId, mailbox: null, mailboxError: null, changeError: null, changed: null});
    if (user.State !== 'ENABLED') return;
    const controller = new AbortController();
    this.reading = controller;
    const org = this.state.org;
    try {
      const mailbox = await workMailCall(this.request, this.region, 'GetMailboxDetails', {OrganizationId: org, UserId: userId}, controller.signal);
      if (this.reading === controller && this.state.userId === userId && this.state.org === org) this.set({mailbox});
    } catch (error) {
      if (this.reading === controller && this.state.userId === userId && this.state.org === org) this.set({mailboxError: readableError(error)});
    }
  }

  // Runs one change, then reloads the list. The organization and user are
  // the ones selected when the change started.
  async change(operation, input, message) {
    if (this.state.changing || !validOrganization(this.state.org)) return;
    const org = this.state.org;
    const userId = this.state.userId;
    this.set({changing: true, changeError: null, changed: null});
    try {
      await workMailCall(this.request, this.region, operation, {OrganizationId: org, ...input});
    } catch (error) {
      this.set({changing: false, changeError: readableError(error)});
      return;
    }
    this.set({changing: false});
    if (this.disposed || this.state.org !== org) return;
    await this.load(org);
    if (userId && operation !== 'DeleteUser' && this.state.users?.some(user => user.Id === userId)) await this.select(userId);
    // A later load or selection of another organization replaced this one.
    if (this.state.org === org) this.set({changed: message});
  }

  createUser(name, displayName) {
    if (!validUserName(name) || !validDisplayName(displayName)) return Promise.resolve();
    return this.change('CreateUser', {Name: name, DisplayName: displayName}, 'User ' + name + ' created');
  }

  enable(address) {
    if (!this.state.userId || !validEmail(address)) return Promise.resolve();
    return this.change('RegisterToWorkMail', {EntityId: this.state.userId, Email: address}, 'Mailbox enabled');
  }

  disable() {
    if (!this.state.userId) return Promise.resolve();
    return this.change('DeregisterFromWorkMail', {EntityId: this.state.userId}, 'Mailbox disabled');
  }

  remove() {
    if (!this.state.userId) return Promise.resolve();
    return this.change('DeleteUser', {UserId: this.state.userId}, 'User deleted');
  }

  setQuota(quota) {
    if (!this.state.userId || !validQuota(quota)) return Promise.resolve();
    return this.change('UpdateMailboxQuota', {UserId: this.state.userId, MailboxQuota: Number(String(quota).trim())}, 'Quota updated');
  }
}
