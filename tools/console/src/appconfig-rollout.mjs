// Pure helpers for the AppConfig rollout panel (AppConfig API 2019-10-09).
const seg = encodeURIComponent;
const profileBase = (app, profile) => `/applications/${seg(app)}/configurationprofiles/${seg(profile)}`;
const deploymentBase = (app, env) => `/applications/${seg(app)}/environments/${seg(env)}/deployments`;

export function formatPercentage(value) {
  const number = Number(value);
  if (value === undefined || value === null || value === '' || !Number.isFinite(number)) return '-';
  return `${Math.round(Math.min(100, Math.max(0, number)) * 10) / 10}%`;
}

export function formatTimestamp(value) {
  if (value === undefined || value === null || value === '') return '-';
  const date = new Date(typeof value === 'number' ? value * 1000 : value);
  return Number.isNaN(date.getTime()) ? String(value) : date.toISOString();
}

export function hostedVersionRows(items) {
  return (Array.isArray(items) ? items : []).map(v => ({
    version: v.VersionNumber, label: v.VersionLabel || '', contentType: v.ContentType || '', description: v.Description || '',
  })).sort((a, b) => b.version - a.version);
}

export function deploymentRows(items) {
  return (Array.isArray(items) ? items : []).map(d => ({
    number: d.DeploymentNumber, version: d.ConfigurationVersion || '', state: d.State || '',
    percentage: formatPercentage(d.PercentageComplete), startedAt: formatTimestamp(d.StartedAt), completedAt: formatTimestamp(d.CompletedAt),
  })).sort((a, b) => b.number - a.number);
}

export function eventLogRows(deployment) {
  return (Array.isArray(deployment?.EventLog) ? deployment.EventLog : []).map(e => ({
    type: e.EventType || '', triggeredBy: e.TriggeredBy || '', description: e.Description || '', occurredAt: formatTimestamp(e.OccurredAt),
  }));
}

// Maps a failed ValidateConfiguration body to table rows, or null when the body carries no violation list.
export function validationRows(body) {
  const list = body?.Details?.InvalidConfiguration;
  if (!Array.isArray(list)) return null;
  return list.map(v => ({constraint: v.Constraint || '', location: v.Location || '', reason: v.Reason || '', type: v.Type || '', value: v.Value ?? ''}));
}

export function hostedVersionsRequest(app, profile) {
  return {path: profileBase(app, profile) + '/hostedconfigurationversions?max_results=50', method: 'GET', headers: {}};
}

export function createVersionRequest(app, profile, {content, contentType, label, description}) {
  const headers = {'Content-Type': contentType};
  if (label) headers.VersionLabel = label;
  if (description) headers.Description = description;
  return {path: profileBase(app, profile) + '/hostedconfigurationversions', method: 'POST', headers, body: content};
}

export function validateRequest(app, profile, version) {
  return {path: profileBase(app, profile) + '/validators?' + new URLSearchParams({configuration_version: String(version)}), method: 'POST', headers: {}};
}

export function deploymentsRequest(app, env) {
  return {path: deploymentBase(app, env) + '?max_results=50', method: 'GET', headers: {}};
}

export function deploymentRequest(app, env, number) {
  return {path: deploymentBase(app, env) + '/' + seg(number), method: 'GET', headers: {}};
}

export function startDeploymentRequest(app, env, {strategy, profile, version, description}) {
  const input = {DeploymentStrategyId: strategy, ConfigurationProfileId: profile, ConfigurationVersion: String(version)};
  if (description) input.Description = description;
  return {path: deploymentBase(app, env), method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify(input)};
}

export function stopDeploymentRequest(app, env, number, revert) {
  return {path: deploymentBase(app, env) + '/' + seg(number), method: 'DELETE', headers: revert ? {'Allow-Revert': 'true'} : {}};
}

// pagedPath continues a listing request after the token of the previous page.
export function pagedPath(path, token) {
  return token ? path + (path.includes('?') ? '&' : '?') + 'next_token=' + encodeURIComponent(token) : path;
}
