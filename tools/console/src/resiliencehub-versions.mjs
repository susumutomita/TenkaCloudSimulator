// Native AWS Resilience Hub calls for the draft template and the published
// versions of one application. Every value shown comes from a response of the
// simulator's own REST API and is checked against the application it was
// asked for. No assessment exists: the simulator has no engine for one.
export const resilienceHubVersionOperations = ['PutDraftAppVersionTemplate', 'DescribeAppVersionTemplate', 'PublishAppVersion', 'ListAppVersions'];
// The template size quota of the "AWS Resilience Hub endpoints and quotas" page.
export const resilienceHubTemplateBytes = 51200;

const appArn = /^arn:aws:resiliencehub:([a-z0-9-]+):([0-9]{12}):app\/[0-9a-f-]{36}$/;
const versionName = /^\S{1,50}$/;
// An application keeps at most 100 published versions, listed 100 per page.
const maxPages = 5;

// The application of a DescribeApp detail row, or null when the row is not an
// application of the selected Region that this panel can address.
export function resilienceHubApp(service, resource, detail, region) {
  if (service?.model !== 'resiliencehub' || resource?.kind !== 'app' ||
      !resilienceHubVersionOperations.every(operation => service.operations?.includes(operation))) return null;
  const arn = detail?.appArn, match = typeof arn === 'string' ? appArn.exec(arn) : null;
  if (!match || match[1] !== region || typeof detail.name !== 'string' || !detail.name) return null;
  return {arn, name: detail.name};
}

export function versionRow(item) {
  if (!item || typeof item !== 'object' || typeof item.appVersion !== 'string' || !versionName.test(item.appVersion) ||
      !Number.isSafeInteger(item.identifier) || item.identifier < 1 ||
      (item.appVersion !== 'release' && item.appVersion !== String(item.identifier)) ||
      typeof item.creationTime !== 'number' || !Number.isFinite(item.creationTime) || item.creationTime < 0 ||
      (item.versionName !== undefined && (typeof item.versionName !== 'string' || !versionName.test(item.versionName)))) throw Error('Invalid application version.');
  return {version: item.appVersion, identifier: item.identifier, name: item.versionName || '', created: new Date(Math.round(item.creationTime * 1000)).toISOString()};
}

// Counts of a stored template for display. The simulator validated the
// template when it stored it; a body this cannot read is reported, not guessed.
export function templateSummary(body) {
  let template;
  try { template = JSON.parse(body); } catch { throw Error('The stored template is not JSON.'); }
  if (!template || typeof template !== 'object' || Array.isArray(template)) throw Error('The stored template is not a JSON object.');
  const list = value => value === undefined ? [] : value;
  const resources = list(template.resources), components = list(template.appComponents), excluded = list(template.excludedResources?.logicalResourceIds);
  if (![resources, components, excluded].every(Array.isArray)) throw Error('The stored template has an unexpected structure.');
  return {
    resources: resources.map(item => ({name: String(item?.name ?? ''), type: String(item?.type ?? '')})),
    components: components.map(item => ({name: String(item?.name ?? ''), type: String(item?.type ?? ''), resources: Array.isArray(item?.resourceNames) ? item.resourceNames.length : 0})),
    excluded: excluded.length,
  };
}

// Reasons a draft cannot be sent, or '' when it can. The server repeats and
// extends these checks.
export function draftProblem(body) {
  if (typeof body !== 'string' || !body.trim()) return 'empty';
  if (new TextEncoder().encode(body).length > resilienceHubTemplateBytes) return 'size';
  try {
    const value = JSON.parse(body);
    if (!value || typeof value !== 'object' || Array.isArray(value)) return 'object';
  } catch { return 'json'; }
  return '';
}

export function versionNameProblem(name) {
  return name === '' || versionName.test(name) ? '' : 'name';
}

// The console's shared request function throws for every refused call; a
// response that reaches this point succeeded, possibly without a body.
async function post(request, region, path, input, signal) {
  const response = await request(path, {method: 'POST', signal, redirect: 'error', body: JSON.stringify(input),
    headers: {'Content-Type': 'application/json', 'X-Simulator-Service': 'resiliencehub', 'X-Simulator-Region': region}});
  // A 204 or any other empty body is read as no document, never as a result.
  try { const text = await response.text(); return text ? JSON.parse(text) : null; } catch { return null; }
}

// Reads every page of ListAppVersions, following each token once.
export async function listAppVersions(request, region, app, signal) {
  const rows = [], tokens = new Set();
  let token;
  for (let page = 0; ; page++) {
    if (page === maxPages) throw Error('The application returned more pages than it can hold.');
    const output = await post(request, region, '/list-app-versions', token ? {appArn: app.arn, nextToken: token} : {appArn: app.arn}, signal);
    if (!Array.isArray(output?.appVersions)) throw Error('Invalid application version list.');
    for (const item of output.appVersions) rows.push(versionRow(item));
    token = output.nextToken;
    if (token === undefined || token === null) return rows;
    if (typeof token !== 'string' || !token || tokens.has(token) || !output.appVersions.length) throw Error('Invalid application version page token.');
    tokens.add(token);
  }
}

// The template of one version. A ResourceNotFoundException (no draft stored
// yet, no such version, or the application is gone) is returned as
// {missing: <the server's message>} instead of thrown: it is an answer, not a
// failure of the panel. The console's shared request function throws
// "<status>: <message>" with the error type in code.
export async function describeTemplate(request, region, app, version, signal) {
  let output;
  try {
    output = await post(request, region, '/describe-app-version-template', {appArn: app.arn, appVersion: version}, signal);
  } catch (error) {
    if (error.code === 'ResourceNotFoundException') return {version, missing: error.message.replace(/^404: /, '')};
    throw error;
  }
  if (output?.appArn !== app.arn || output.appVersion !== version || typeof output.appTemplateBody !== 'string') throw Error('Invalid application version template.');
  return {version, body: output.appTemplateBody, summary: templateSummary(output.appTemplateBody)};
}

export async function putDraft(request, region, app, body, signal) {
  if (draftProblem(body)) throw Error('The draft template cannot be sent.');
  const output = await post(request, region, '/put-draft-app-version-template', {appArn: app.arn, appTemplateBody: body}, signal);
  if (output?.appArn !== app.arn || output.appVersion !== 'draft') throw Error('Invalid draft template result.');
}

export async function publishVersion(request, region, app, name, signal) {
  if (versionNameProblem(name)) throw Error('The version name cannot be sent.');
  const output = await post(request, region, '/publish-app-version', name ? {appArn: app.arn, versionName: name} : {appArn: app.arn}, signal);
  if (output?.appArn !== app.arn || output.appVersion !== 'release' || !Number.isSafeInteger(output.identifier) || output.identifier < 1 ||
      (name ? output.versionName !== name : output.versionName !== undefined)) throw Error('Invalid publish result.');
  return output.identifier;
}

// Loads the template of the selected version, latest selection wins. A new
// selection aborts the load of the previous one and clears what was shown
// before its own answer arrives; an answer for an earlier selection, however
// late, is dropped. update receives {version, loading, template, missing, error};
// missing is the server's message for a version that does not exist, or ''.
export function templateLoader(load, update) {
  let current = null;
  return {
    select(version) {
      current?.abort();
      const controller = current = new AbortController();
      update({version, loading: true, template: null, missing: '', error: ''});
      const settle = state => {if (current === controller && !controller.signal.aborted) update({version, loading: false, template: null, missing: '', error: '', ...state});};
      return load(version, controller.signal).then(template => settle(template.missing ? {missing: template.missing} : {template}), error => settle({error: error.message}));
    },
    stop() { current?.abort(); current = null; },
  };
}
