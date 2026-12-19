// Native AWS CodePipeline calls and view state for the executions of one
// pipeline. Everything shown comes from a response of the simulator's own API.
export const executionOperations = ['StartPipelineExecution', 'StopPipelineExecution', 'GetPipelineState', 'ListPipelineExecutions', 'PutApprovalResult'];
export const TARGET_PREFIX = 'CodePipeline_20150709.';
export const PAGE_SIZE = 10;

const pipelineName = /^[A-Za-z0-9.@_-]{1,100}$/;
const uuid = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;
const text = value => typeof value === 'string' ? value : '';
const list = value => Array.isArray(value) ? value : [];
const object = value => value !== null && typeof value === 'object' && !Array.isArray(value) ? value : {};

// The name of the pipeline of a detail row this panel can run, or null.
export function executionsAvailable(service, resource, detail) {
  if (service?.model !== 'codepipeline' || resource?.kind !== 'pipeline' ||
      !executionOperations.every(operation => service.operations?.includes(operation))) return null;
  return typeof detail?.name === 'string' && pipelineName.test(detail.name) ? detail.name : null;
}

// Every response is JSON; an empty or 204 body is an empty object.
export function parseBody(body) {
  const trimmed = String(body ?? '').trim();
  if (!trimmed) return {};
  const value = JSON.parse(trimmed);
  if (value === null || typeof value !== 'object' || Array.isArray(value)) throw Error('CodePipeline returned an unexpected body.');
  return value;
}

export async function call(request, region, operation, input, signal) {
  const response = await request('/', {method: 'POST', signal, redirect: 'error',
    headers: {'Content-Type': 'application/x-amz-json-1.1', 'X-Simulator-Region': region, 'X-Amz-Target': TARGET_PREFIX + operation},
    body: JSON.stringify(input)});
  const body = parseBody(await response.text());
  if (!response.ok) throw Error(text(body.message) || text(body.Message) || text(body.__type) || 'HTTP ' + response.status);
  return body;
}

// JSON 1.1 timestamps are epoch seconds.
export function formatTime(seconds) {
  return typeof seconds === 'number' && Number.isFinite(seconds) ? new Date(Math.round(seconds * 1000)).toISOString() : '';
}

export function executionRows(page) {
  return list(page?.pipelineExecutionSummaries).filter(row => uuid.test(text(row?.pipelineExecutionId))).map(row => ({
    id: row.pipelineExecutionId, status: text(row.status), started: formatTime(row.startTime), updated: formatTime(row.lastUpdateTime),
    revisions: list(row.sourceRevisions).map(revision => text(revision?.revisionId)).filter(Boolean).join(', '),
    stopReason: text(object(row.stopTrigger).reason),
  }));
}

// One row per action of GetPipelineState, with the stage's latest and inbound executions.
export function stageRows(state) {
  return list(state?.stageStates).map(stage => {
    const inbound = [object(stage?.inboundExecution).pipelineExecutionId, ...list(stage?.inboundExecutions).map(e => object(e).pipelineExecutionId)]
      .filter(id => uuid.test(text(id)));
    const latest = object(stage?.latestExecution);
    return {
      name: text(stage?.stageName), status: text(latest.status), execution: uuid.test(text(latest.pipelineExecutionId)) ? latest.pipelineExecutionId : '', inbound,
      actions: list(stage?.actionStates).map(action => {
        const run = object(action?.latestExecution);
        return {name: text(action?.actionName), status: text(run.status), summary: text(run.summary), changed: formatTime(run.lastStatusChange),
          token: run.status === 'InProgress' && uuid.test(text(run.token)) ? run.token : '',
          error: [text(object(run.errorDetails).code), text(object(run.errorDetails).message)].filter(Boolean).join(': ')};
      }),
    };
  });
}

// createView owns the requests and the state of one selected pipeline. Each
// section (executions, state, action) keeps its own error. A newer request of
// a section aborts the older one, and a response is applied only while it is
// the newest request of a view that has not been disposed, so a slow answer
// for a previous selection or page can never replace what is shown.
export function createView({request, region, name, onChange, pageSize = PAGE_SIZE}) {
  const view = {
    executions: {loading: false, error: '', rows: [], page: 0, hasNext: false},
    state: {loading: false, error: '', stages: []},
    action: {pending: false, error: '', notice: ''},
  };
  // tokens[i] is the nextToken that loads page i; the first page has none.
  const tokens = [undefined];
  const running = {executions: null, state: null, action: null};
  let disposed = false;
  const publish = () => { if (!disposed) onChange({executions: {...view.executions}, state: {...view.state}, action: {...view.action}}); };
  const begin = section => {
    running[section]?.abort();
    const controller = new AbortController();
    running[section] = controller;
    return controller;
  };
  const current = (section, controller) => !disposed && running[section] === controller;

  async function loadExecutions(page) {
    const controller = begin('executions');
    view.executions = {...view.executions, loading: true, error: ''};
    publish();
    try {
      const input = {pipelineName: name, maxResults: pageSize, ...(tokens[page] ? {nextToken: tokens[page]} : {})};
      const body = await call(request, region, 'ListPipelineExecutions', input, controller.signal);
      if (!current('executions', controller)) return;
      const next = text(body.nextToken);
      tokens.length = page + 1;
      if (next) tokens[page + 1] = next;
      view.executions = {loading: false, error: '', rows: executionRows(body), page, hasNext: !!next};
    } catch (error) {
      if (!current('executions', controller)) return;
      view.executions = {...view.executions, loading: false, error: error.message};
    }
    publish();
  }

  async function loadState() {
    const controller = begin('state');
    view.state = {...view.state, loading: true, error: ''};
    publish();
    try {
      const body = await call(request, region, 'GetPipelineState', {name}, controller.signal);
      if (!current('state', controller)) return;
      view.state = {loading: false, error: '', stages: stageRows(body)};
    } catch (error) {
      if (!current('state', controller)) return;
      view.state = {...view.state, loading: false, error: error.message};
    }
    publish();
  }

  // One write at a time. Its result is reported in the action section only;
  // both lists are then read again and report their own failures.
  async function write(operation, input, notice) {
    if (disposed || view.action.pending) return false;
    const controller = begin('action');
    view.action = {pending: true, error: '', notice: ''};
    publish();
    try {
      const body = await call(request, region, operation, input, controller.signal);
      if (!current('action', controller)) return false;
      view.action = {pending: false, error: '', notice: notice(body)};
    } catch (error) {
      if (!current('action', controller)) return false;
      view.action = {pending: false, error: error.message, notice: ''};
      publish();
      return false;
    }
    publish();
    await Promise.all([loadExecutions(0), loadState()]);
    return true;
  }

  return {
    load: () => Promise.all([loadExecutions(0), loadState()]),
    refreshExecutions: () => loadExecutions(view.executions.page),
    refreshState: loadState,
    next: () => view.executions.hasNext ? loadExecutions(view.executions.page + 1) : Promise.resolve(),
    previous: () => view.executions.page > 0 ? loadExecutions(view.executions.page - 1) : Promise.resolve(),
    start: () => write('StartPipelineExecution', {name}, body => 'Started ' + text(body.pipelineExecutionId)),
    stop: (id, abandon) => write('StopPipelineExecution', {pipelineName: name, pipelineExecutionId: id, abandon: !!abandon}, () => 'Stop requested for ' + id),
    answer: (stage, action, token, status, summary) => write('PutApprovalResult',
      {pipelineName: name, stageName: stage, actionName: action, token, result: {summary, status}}, () => status + ' ' + stage + '/' + action),
    dispose: () => { disposed = true; for (const controller of Object.values(running)) controller?.abort(); },
  };
}
