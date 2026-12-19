// Pure helpers for the AWS Fault Injection Service experiments panel.
export const FIS_OPERATIONS = ['StartExperiment', 'StopExperiment', 'GetExperiment', 'ListExperiments', 'ListExperimentResolvedTargets', 'ListExperimentTemplates'];
export const PAGE_LIMIT = 50;

// An empty or 204 body is an empty object.
export function parseBody(text) {
  const trimmed = String(text || '').trim();
  return trimmed ? JSON.parse(trimmed) : {};
}

// One REST-JSON request to the local AWS FIS API of a Region.
export async function fisCall(request, region, method, path, body, signal) {
  const headers = {'X-Simulator-Service': 'fis', 'X-Simulator-Region': region};
  const options = {method, signal, redirect: 'error', headers};
  if (body !== undefined) {
    headers['Content-Type'] = 'application/json';
    options.body = JSON.stringify(body);
  }
  const response = await request(path, options);
  let parsed = {};
  try {
    parsed = parseBody(await response.text());
  } catch (error) {
    if (response.ok) throw error;
  }
  if (!response.ok) throw Error(parsed.message || parsed.Message || 'HTTP ' + response.status);
  return parsed;
}

// Follows nextToken until it is absent. The first request carries no token and
// each later request carries the token the previous page returned. It stops at
// PAGE_LIMIT pages and says so rather than looking complete.
export async function collectPages(fetchPage, pick) {
  const items = [];
  let token;
  for (let page = 0; page < PAGE_LIMIT; page++) {
    const result = await fetchPage(token);
    items.push(...(pick(result) || []));
    token = result.nextToken;
    if (!token) return {items, truncated: false};
  }
  return {items, truncated: true};
}

function pageQuery(token) {
  return token ? '?nextToken=' + encodeURIComponent(token) : '';
}

export function listExperiments(call, signal) {
  return collectPages(token => call('GET', '/experiments' + pageQuery(token), undefined, signal), page => page.experiments);
}

export function listTemplates(call, signal) {
  return collectPages(token => call('GET', '/experimentTemplates' + pageQuery(token), undefined, signal), page => page.experimentTemplates);
}

// The experiment and all of its resolved targets, read for one identifier.
export async function loadDetail(call, id, signal) {
  const path = '/experiments/' + encodeURIComponent(id);
  const {experiment} = await call('GET', path, undefined, signal);
  const targets = await collectPages(token => call('GET', path + '/resolvedTargets' + pageQuery(token), undefined, signal), page => page.resolvedTargets);
  return {id, experiment, targets: targets.items, truncated: targets.truncated};
}

// Tracks the newest selection. begin() aborts the load of the previous
// selection; a result is kept only while its ticket is still the newest.
export function latestSelection() {
  let current = null;
  return {
    begin(id) {
      current?.controller.abort();
      const ticket = {id, controller: new AbortController()};
      current = ticket;
      return {id, signal: ticket.controller.signal, current: () => current === ticket};
    },
    cancel() {
      current?.controller.abort();
      current = null;
    },
  };
}

export function formatTime(seconds) {
  return seconds ? new Date(Math.round(Number(seconds) * 1000)).toISOString() : '';
}

// Newest experiment first.
export function experimentRows(experiments) {
  return experiments.map(e => ({id: e.id, template: e.experimentTemplateId || '', status: e.state?.status || '', reason: e.state?.reason || '',
    mode: e.experimentOptions?.actionsMode || '', created: Number(e.creationTime) || 0}))
    .sort((a, b) => b.created - a.created || a.id.localeCompare(b.id));
}

export function actionRows(experiment) {
  return Object.entries(experiment?.actions || {}).map(([name, action]) => ({name, actionId: action.actionId || '', status: action.state?.status || '',
    reason: action.state?.reason || '', duration: action.parameters?.duration || '', after: (action.startAfter || []).join(', '),
    started: Number(action.startTime) || 0, ended: Number(action.endTime) || 0}))
    .sort((a, b) => a.name.localeCompare(b.name));
}

export function targetRows(targets) {
  return targets.map((target, index) => ({key: index + ':' + target.targetName, name: target.targetName || '', type: target.resourceType || '',
    arn: target.targetInformation?.arn || ''}));
}

export function templateOptions(templates) {
  return templates.map(t => ({value: t.id, label: t.id, description: t.description || ''})).sort((a, b) => a.value.localeCompare(b.value));
}

export function startBody(templateId, preview, token) {
  const body = {clientToken: token, experimentTemplateId: templateId};
  if (preview) body.experimentOptions = {actionsMode: 'skip-all'};
  return body;
}

// Stop is offered only for the selected experiment, and only once the detail
// shown was loaded for that same experiment and says it is running.
export function stoppable(selectedId, detail) {
  return !!selectedId && !!detail && detail.id === selectedId && detail.experiment?.id === selectedId && detail.experiment?.state?.status === 'running';
}

export function statusType(status) {
  return {running: 'in-progress', completed: 'success', stopped: 'stopped', failed: 'error', pending: 'pending', cancelled: 'stopped', skipped: 'info'}[status] || 'info';
}
