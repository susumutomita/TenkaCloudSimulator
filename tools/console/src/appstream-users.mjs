// Amazon WorkSpaces Applications user pool, user-stack assignments and
// fleet-stack associations through the native JSON API. The simulator sends
// no email (every user is created with MessageAction SUPPRESS) and never
// starts a fleet, so DescribeSessions always answers an empty list.
export const appStreamTarget = 'PhotonAdminProxyService';
export const appStreamUserOperations = ['CreateUser', 'DescribeUsers', 'EnableUser', 'DisableUser', 'DeleteUser',
  'BatchAssociateUserStack', 'BatchDisassociateUserStack', 'DescribeUserStackAssociations',
  'AssociateFleet', 'DisassociateFleet', 'ListAssociatedStacks', 'DescribeSessions'];
const maxPages = 200;

export function appStreamUsersPanel(service) {
  return service?.model === 'appstream' && appStreamUserOperations.every(operation => service.operations?.includes(operation));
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

// The console's request rejects a non-2xx answer; a 2xx answer may be empty.
export async function appStreamCall(request, region, operation, input, signal) {
  const response = await request('/', {method: 'POST', signal, redirect: 'error', body: JSON.stringify(input ?? {}),
    headers: {'Content-Type': 'application/x-amz-json-1.1', 'X-Amz-Target': appStreamTarget + '.' + operation, 'X-Simulator-Service': 'appstream', 'X-Simulator-Region': region}});
  const body = readBody(await response.text());
  if (body.unreadable) throw Error('Unexpected ' + operation + ' response.');
  return body;
}

// Reads every page of a list, following each NextToken; the first page has none.
export async function appStreamAll(request, region, operation, input, member, signal) {
  const items = [];
  let token;
  for (let page = 0; page < maxPages; page++) {
    const output = await appStreamCall(request, region, operation, token ? {...input, NextToken: token} : input, signal);
    if (!Array.isArray(output[member])) throw Error('Unexpected ' + operation + ' response.');
    items.push(...output[member]);
    token = output.NextToken;
    if (!token) return items;
  }
  throw Error(operation + ' did not finish within ' + maxPages + ' pages.');
}

const namePattern = /^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,100}$/;
const personPattern = /^[A-Za-z0-9_\-\s]+$/;

export function validName(value) { return namePattern.test(String(value ?? '')); }

export function createUserInput(form) {
  const email = String(form.email ?? '').trim();
  if (!email || email.length > 128 || /\s/.test(email)) throw Error('Enter the user email address.');
  const input = {UserName: email, AuthenticationType: 'USERPOOL', MessageAction: 'SUPPRESS'};
  for (const [key, member] of [['first', 'FirstName'], ['last', 'LastName']]) {
    if (form[key]) {
      if (!personPattern.test(form[key])) throw Error(member + ' may use letters, digits, spaces, _ and -.');
      input[member] = form[key];
    }
  }
  return input;
}

function association(stack, user) {
  return {UserStackAssociations: [{StackName: stack, UserName: user, AuthenticationType: 'USERPOOL'}]};
}

// The panel state. The user list, the selected user's stacks, a fleet's
// stacks, the session check and each write keep their own error. Selecting
// another user or fleet aborts the reads for the previous one and drops their
// answers; a write reports only while its user or fleet is still selected.
export class AppStreamUsersView {
  constructor(request, region, notify) {
    this.request = request;
    this.region = region;
    this.notify = notify ?? (() => {});
    this.state = {users: null, usersError: null, user: null, userStacks: null, userStacksError: null,
      fleet: null, fleetStacks: null, fleetStacksError: null, sessions: null, sessionsError: null,
      busy: false, writeError: null, written: null};
    this.reads = {};
    this.disposed = false;
  }

  set(patch) {
    this.state = {...this.state, ...patch};
    if (!this.disposed) this.notify(this.state);
  }

  dispose() {
    this.disposed = true;
    for (const c of Object.values(this.reads)) c?.abort();
  }

  begin(key) {
    this.reads[key]?.abort();
    const controller = new AbortController();
    this.reads[key] = controller;
    return controller;
  }

  current(key, controller) { return !this.disposed && this.reads[key] === controller; }

  async loadUsers() {
    const c = this.begin('users');
    this.set({users: null, usersError: null});
    try {
      const users = await appStreamAll(this.request, this.region, 'DescribeUsers', {AuthenticationType: 'USERPOOL'}, 'Users', c.signal);
      if (this.current('users', c)) this.set({users});
    } catch (error) {
      if (this.current('users', c)) this.set({users: [], usersError: error.message});
    }
  }

  selectUser(user) {
    this.set({user, userStacks: null, userStacksError: null, writeError: null, written: null});
    return this.loadUserStacks(user);
  }

  async loadUserStacks(user) {
    const c = this.begin('userStacks');
    try {
      const items = await appStreamAll(this.request, this.region, 'DescribeUserStackAssociations', {UserName: user, AuthenticationType: 'USERPOOL'}, 'UserStackAssociations', c.signal);
      if (this.current('userStacks', c) && this.state.user === user) this.set({userStacks: items.map(item => item.StackName)});
    } catch (error) {
      if (this.current('userStacks', c) && this.state.user === user) this.set({userStacks: [], userStacksError: error.message});
    }
  }

  selectFleet(fleet) {
    if (!validName(fleet)) {
      this.reads.fleetStacks?.abort();
      this.set({fleet: null, fleetStacks: null, fleetStacksError: 'Enter a fleet name.', sessions: null, sessionsError: null});
      return Promise.resolve();
    }
    this.set({fleet, fleetStacks: null, fleetStacksError: null, sessions: null, sessionsError: null, writeError: null, written: null});
    return this.loadFleetStacks(fleet);
  }

  async loadFleetStacks(fleet) {
    const c = this.begin('fleetStacks');
    try {
      const names = await appStreamAll(this.request, this.region, 'ListAssociatedStacks', {FleetName: fleet}, 'Names', c.signal);
      if (this.current('fleetStacks', c) && this.state.fleet === fleet) this.set({fleetStacks: names});
    } catch (error) {
      if (this.current('fleetStacks', c) && this.state.fleet === fleet) this.set({fleetStacks: [], fleetStacksError: error.message});
    }
  }

  async checkSessions(stack) {
    const fleet = this.state.fleet;
    if (!fleet || !validName(stack)) return;
    const c = this.begin('sessions');
    this.set({sessions: null, sessionsError: null});
    try {
      const output = await appStreamCall(this.request, this.region, 'DescribeSessions', {StackName: stack, FleetName: fleet}, c.signal);
      if (!Array.isArray(output.Sessions)) throw Error('Unexpected DescribeSessions response.');
      if (this.current('sessions', c) && this.state.fleet === fleet) this.set({sessions: {stack, items: output.Sessions}});
    } catch (error) {
      if (this.current('sessions', c) && this.state.fleet === fleet) this.set({sessionsError: error.message});
    }
  }

  // A write keeps the selection it started with: its answer is dropped when
  // the user or fleet changed meanwhile, and only then is nothing reloaded.
  async write(scope, operation, input, reload, message) {
    const key = scope === 'fleet' ? 'fleet' : 'user';
    const target = this.state[key];
    this.set({busy: true, writeError: null, written: null});
    try {
      const output = await appStreamCall(this.request, this.region, operation, input);
      const failed = Array.isArray(output.errors) ? output.errors : [];
      if (this.disposed || this.state[key] !== target) return;
      if (failed.length) this.set({writeError: failed.map(item => item.ErrorCode + ': ' + (item.ErrorMessage ?? '')).join('; ')});
      else this.set({written: message});
      await reload();
    } catch (error) {
      if (!this.disposed && this.state[key] === target) this.set({writeError: error.message});
    } finally {
      this.set({busy: false});
    }
  }

  createUser(form) {
    let input;
    try {
      input = createUserInput(form);
    } catch (error) {
      this.set({writeError: error.message});
      return Promise.resolve();
    }
    return this.write('user', 'CreateUser', input, () => this.loadUsers(), 'Created ' + input.UserName);
  }

  setUser(operation) {
    const user = this.state.user;
    if (!user) return Promise.resolve();
    const reload = operation === 'DeleteUser' ? async () => {this.set({user: null, userStacks: null}); await this.loadUsers();} : () => this.loadUsers();
    return this.write('user', operation, {UserName: user, AuthenticationType: 'USERPOOL'}, reload, operation + ' ' + user);
  }

  assignStack(stack, on) {
    const user = this.state.user;
    if (!user || !validName(stack)) return Promise.resolve();
    return this.write('user', on ? 'BatchAssociateUserStack' : 'BatchDisassociateUserStack', association(stack, user), () => this.loadUserStacks(user), (on ? 'Assigned ' : 'Removed ') + stack);
  }

  associateStack(stack, on) {
    const fleet = this.state.fleet;
    if (!fleet || !validName(stack)) return Promise.resolve();
    return this.write('fleet', on ? 'AssociateFleet' : 'DisassociateFleet', {FleetName: fleet, StackName: stack}, () => this.loadFleetStacks(fleet), (on ? 'Associated ' : 'Disassociated ') + stack);
  }
}
