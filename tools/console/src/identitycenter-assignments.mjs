// State and requests of the IAM Identity Center account assignment panel.
// The store has no React in it, so its request ordering can be tested.
export const PRINCIPAL_ID = /^([0-9a-f]{10}-)?[A-Fa-f0-9]{8}-[A-Fa-f0-9]{4}-[A-Fa-f0-9]{4}-[A-Fa-f0-9]{4}-[A-Fa-f0-9]{12}$/;
export const PRINCIPAL_TYPES = ['USER', 'GROUP'];
export const PAGE_SIZE = 20;

export function validPrincipalId(value) {
  return PRINCIPAL_ID.test(String(value ?? ''));
}

// An empty body is a valid answer. A body that is not a JSON object is
// marked, never thrown, so the caller reports the HTTP status.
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

// CreatedDate is epoch seconds on the wire.
export function createdAt(seconds) {
  return typeof seconds === 'number' && Number.isFinite(seconds) ? new Date(seconds * 1000).toISOString() : '-';
}

const emptyList = () => ({items: [], error: '', loading: false});
const emptyPage = () => ({items: [], error: '', loading: false, page: 0, tokens: [undefined], more: false});

export function createAssignments({request, region, notify = () => {}}) {
  const state = {
    instances: emptyList(), instance: '', account: '', sets: emptyList(), set: '',
    assignments: emptyPage(), creations: emptyList(), deletions: emptyList(), write: {busy: false, error: '', success: ''},
  };
  // One controller per section: a newer load of a section aborts the older one.
  const active = {};
  let closed = false;
  const changed = () => { if (!closed) notify(); };

  async function call(operation, input, signal) {
    const response = await request('/', {method: 'POST', signal,
      headers: {'Content-Type': 'application/x-amz-json-1.1', 'X-Amz-Target': 'SWBExternalService.' + operation, 'X-Simulator-Region': region},
      body: JSON.stringify(input)});
    const body = readBody(await response.text());
    if (!response.ok || body.unreadable) throw Error(errorMessage(response.status, body));
    return body;
  }

  // Follows NextToken to the end, so the panel shows what the API lists.
  async function all(operation, input, member, signal) {
    const items = [];
    let token;
    do {
      const body = await call(operation, token ? {...input, NextToken: token} : input, signal);
      items.push(...(body[member] || []));
      token = body.NextToken;
    } while (token);
    return items;
  }

  function begin(section) {
    active[section]?.abort();
    const controller = new AbortController();
    active[section] = controller;
    return controller;
  }

  function stop(...sections) {
    for (const section of sections) {
      active[section]?.abort();
      delete active[section];
    }
  }

  // load runs one section's request. Its result is applied only while its
  // controller is still the section's current one.
  async function load(section, target, work, apply) {
    const controller = begin(section);
    target.loading = true;
    target.error = '';
    changed();
    try {
      const result = await work(controller.signal);
      if (active[section] !== controller) return;
      apply(result);
    } catch (error) {
      if (active[section] !== controller) return;
      // A failed load shows its error and none of the rows it was meant to
      // replace, so stale rows never stand for the current state.
      target.items = [];
      if ('more' in target) target.more = false;
      target.error = error.message;
    }
    delete active[section];
    target.loading = false;
    changed();
  }

  function loadInstances() {
    return load('instances', state.instances, signal => all('ListInstances', {}, 'Instances', signal), items => {
      state.instances.items = items;
      if (!items.some(item => item.InstanceArn === state.instance)) selectInstance(items[0]?.InstanceArn || '');
    });
  }

  function loadRequests() {
    const instance = state.instance;
    if (!instance) return Promise.resolve();
    return Promise.all([['creations', 'ListAccountAssignmentCreationStatus', 'AccountAssignmentsCreationStatus'], ['deletions', 'ListAccountAssignmentDeletionStatus', 'AccountAssignmentsDeletionStatus']]
      .map(([section, operation, member]) => load(section, state[section], signal => all(operation, {InstanceArn: instance}, member, signal), items => { state[section].items = items; })));
  }

  function loadPage(page) {
    const {instance, set, account} = state;
    if (!instance || !set) return Promise.resolve();
    const list = state.assignments;
    const token = list.tokens[page];
    return load('assignments', list, signal => call('ListAccountAssignments',
      {InstanceArn: instance, AccountId: account, PermissionSetArn: set, MaxResults: PAGE_SIZE, ...(token && {NextToken: token})}, signal), body => {
      list.items = body.AccountAssignments || [];
      list.page = page;
      // The first page stays tokenless; each NextToken opens the next index.
      list.tokens = list.tokens.slice(0, page + 1);
      if (body.NextToken) list.tokens[page + 1] = body.NextToken;
      list.more = !!body.NextToken;
    });
  }

  function selectInstance(arn) {
    stop('sets', 'assignments', 'creations', 'deletions');
    state.instance = arn;
    state.account = state.instances.items.find(item => item.InstanceArn === arn)?.OwnerAccountId || '';
    state.sets = emptyList();
    state.set = '';
    state.assignments = emptyPage();
    state.creations = emptyList();
    state.deletions = emptyList();
    changed();
    if (!arn) return Promise.resolve();
    return Promise.all([loadRequests(), load('sets', state.sets, signal => all('ListPermissionSets', {InstanceArn: arn}, 'PermissionSets', signal), items => { state.sets.items = items; })]);
  }

  function selectSet(arn) {
    stop('assignments');
    state.set = arn;
    state.assignments = emptyPage();
    changed();
    return loadPage(0);
  }

  // A write names the selection it was started for. Its outcome is reported
  // in its own state and never touches the lists' errors; the lists are
  // reloaded only when that selection is still the current one.
  async function write(operation, principalType, principalId) {
    if (state.write.busy || !state.instance || !state.set) return;
    const {instance, set, account} = state;
    state.write = {busy: true, error: '', success: ''};
    changed();
    let outcome;
    try {
      const body = await call(operation, {InstanceArn: instance, TargetId: account, TargetType: 'AWS_ACCOUNT', PermissionSetArn: set, PrincipalType: principalType, PrincipalId: principalId});
      const status = body.AccountAssignmentCreationStatus || body.AccountAssignmentDeletionStatus || {};
      outcome = {busy: false, error: '', success: status.RequestId || ''};
    } catch (error) {
      outcome = {busy: false, error: error.message, success: ''};
    }
    if (closed) return;
    state.write = outcome;
    changed();
    if (outcome.error || state.instance !== instance || state.set !== set) return;
    await Promise.all([loadRequests(), loadPage(state.assignments.page)]);
  }

  return {
    state, loadInstances, selectInstance, selectSet,
    refresh: () => Promise.all([loadRequests(), loadPage(state.assignments.page)]),
    next: () => state.assignments.more ? loadPage(state.assignments.page + 1) : Promise.resolve(),
    previous: () => state.assignments.page > 0 ? loadPage(state.assignments.page - 1) : Promise.resolve(),
    create: (principalType, principalId) => write('CreateAccountAssignment', principalType, principalId),
    remove: item => write('DeleteAccountAssignment', item.PrincipalType, item.PrincipalId),
    close: () => { closed = true; stop(...Object.keys(active)); },
  };
}
