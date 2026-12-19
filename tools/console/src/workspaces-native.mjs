// Native Amazon WorkSpaces calls: directories, images, bundles and
// WorkSpaces, each list following every NextToken the API returns, and the
// Start, Stop and Terminate actions on one selected WorkSpace. No desktop
// exists; every asynchronous step settles on the simulator clock.
export const wspTarget = 'WorkspacesService';
export const wspLists = {
  workspaces: {operation: 'DescribeWorkspaces', member: 'Workspaces'},
  directories: {operation: 'DescribeWorkspaceDirectories', member: 'Directories'},
  bundles: {operation: 'DescribeWorkspaceBundles', member: 'Bundles'},
  images: {operation: 'DescribeWorkspaceImages', member: 'Images'},
};
export const wspActions = {
  StartWorkspaces: 'StartWorkspaceRequests',
  StopWorkspaces: 'StopWorkspaceRequests',
  TerminateWorkspaces: 'TerminateWorkspaceRequests',
};
export const wspOperations = [...Object.values(wspLists).map(list => list.operation), ...Object.keys(wspActions)];
const maxPages = 200;

export function wspPanel(service) {
  return service?.model === 'workspaces' && wspOperations.every(operation => service.operations?.includes(operation));
}

// An empty body (HTTP 200 or 204) is an empty answer.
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
  return (body && !body.unreadable && (body.message || body.Message)) || 'HTTP ' + status;
}

export async function wspCall(request, region, operation, input, signal) {
  const response = await request('/', {method: 'POST', signal, redirect: 'error', body: JSON.stringify(input ?? {}),
    headers: {'Content-Type': 'application/x-amz-json-1.1', 'X-Amz-Target': wspTarget + '.' + operation, 'X-Simulator-Service': 'workspaces', 'X-Simulator-Region': region}});
  const body = readBody(await response.text());
  if (!response.ok || body.unreadable) throw Error(errorMessage(response.status, body));
  return body;
}

// Reads every page of one list: the first page carries no token, each later
// page the token the previous page returned.
export async function wspList(request, region, kind, signal) {
  const {operation, member} = wspLists[kind];
  const items = [];
  let token;
  for (let page = 0; page < maxPages; page++) {
    const output = await wspCall(request, region, operation, token ? {NextToken: token} : {}, signal);
    const list = output[member];
    if (!Array.isArray(list)) throw Error('Unexpected ' + operation + ' response.');
    items.push(...list);
    token = output.NextToken;
    if (!token) return items;
  }
  throw Error(operation + ' did not finish within ' + maxPages + ' pages.');
}

export function formatTime(seconds) {
  return typeof seconds === 'number' ? new Date(seconds * 1000).toISOString() : '-';
}

// Which actions the documented rules allow for a WorkSpace: start and stop
// only AutoStop WorkSpaces, from STOPPED and AVAILABLE; terminate any state
// but SUSPENDED.
export function allowedActions(workspace) {
  if (!workspace) return [];
  const autoStop = ['AUTO_STOP', 'MANUAL'].includes(workspace.WorkspaceProperties?.RunningMode);
  const out = [];
  if (autoStop && workspace.State === 'STOPPED') out.push('StartWorkspaces');
  if (autoStop && ['AVAILABLE', 'IMPAIRED', 'UNHEALTHY', 'ERROR'].includes(workspace.State)) out.push('StopWorkspaces');
  if (!['SUSPENDED', 'TERMINATING', 'TERMINATED'].includes(workspace.State)) out.push('TerminateWorkspaces');
  return out;
}

// The panel state. Each list keeps its own items and error; reloading a list
// aborts the previous load of that list and drops its answer. The selection
// cannot change while an action runs, and an action is sent for the WorkSpace
// selected when it started.
export class WorkSpacesView {
  constructor(request, region, notify) {
    this.request = request;
    this.region = region;
    this.notify = notify ?? (() => {});
    this.state = {selected: null, acting: false, actionError: null, actionDone: null};
    for (const kind of Object.keys(wspLists)) {
      this.state[kind] = null;
      this.state[kind + 'Error'] = null;
    }
    this.loads = {};
    this.disposed = false;
  }

  set(patch) {
    this.state = {...this.state, ...patch};
    if (!this.disposed) this.notify(this.state);
  }

  dispose() {
    this.disposed = true;
    for (const controller of Object.values(this.loads)) controller.abort();
  }

  loadAll() {
    return Promise.all(Object.keys(wspLists).map(kind => this.load(kind)));
  }

  async load(kind) {
    this.loads[kind]?.abort();
    const controller = new AbortController();
    this.loads[kind] = controller;
    this.set({[kind]: null, [kind + 'Error']: null});
    try {
      const items = await wspList(this.request, this.region, kind, controller.signal);
      if (this.loads[kind] === controller) this.set({[kind]: items});
    } catch (error) {
      if (this.loads[kind] === controller) this.set({[kind]: [], [kind + 'Error']: error.message});
    }
  }

  select(id) {
    if (this.state.acting) return false;
    this.set({selected: id, actionError: null, actionDone: null});
    return true;
  }

  async act(operation) {
    const id = this.state.selected;
    if (!id || this.state.acting || !wspActions[operation]) return;
    this.set({acting: true, actionError: null, actionDone: null});
    try {
      const output = await wspCall(this.request, this.region, operation, {[wspActions[operation]]: [{WorkspaceId: id}]});
      if (this.disposed) return;
      const failed = Array.isArray(output.FailedRequests) ? output.FailedRequests : [];
      if (failed.length) this.set({actionError: failed.map(f => (f.ErrorCode ?? '') + ': ' + (f.ErrorMessage ?? '')).join('; ')});
      else this.set({actionDone: operation + ' ' + id});
    } catch (error) {
      if (!this.disposed) this.set({actionError: error.message});
    } finally {
      if (!this.disposed) {
        this.set({acting: false});
        await this.load('workspaces');
      }
    }
  }
}
