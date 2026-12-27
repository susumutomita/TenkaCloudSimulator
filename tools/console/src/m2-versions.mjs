// AWS Mainframe Modernization application versions: pure request helpers and
// a controller that keeps each section's state, so a response for an earlier
// selection never lands under a later one.

export const PAGE_SIZE = 10;
export const OPERATIONS = ['ListApplications', 'ListApplicationVersions', 'GetApplicationVersion',
  'GetApplication', 'ListEnvironments', 'ListDeployments', 'CreateDeployment', 'StartApplication', 'StopApplication',
  'ListBatchJobDefinitions', 'StartBatchJob', 'ListBatchJobExecutions', 'CancelBatchJobExecution'];

export function parseBody(text) {
  return text && text.trim() ? JSON.parse(text) : {};
}

// call sends one rest-json request and returns the decoded body, or throws
// the service message. An empty body (for example 204) is an empty object.
export async function call(request, region, method, path, signal, body) {
  const options = {method, signal, headers: {'X-Simulator-Service': 'm2', 'X-Simulator-Region': region}};
  if (body !== undefined) {
    options.headers['Content-Type'] = 'application/json';
    options.body = JSON.stringify(body);
  }
  const response = await request(path, options);
  const text = await response.text();
  let result;
  try { result = parseBody(text); } catch (error) { if (response.ok) throw error; result = {}; }
  if (!response.ok) throw new Error(result.message || result.Message || 'HTTP ' + response.status);
  return result;
}

export function withToken(path, token, size) {
  const query = [];
  if (size) query.push('maxResults=' + size);
  if (token) query.push('nextToken=' + encodeURIComponent(token));
  return query.length ? path + '?' + query.join('&') : path;
}

// collectPages follows nextToken until the last page.
export async function collectPages(fetchPage, member) {
  const items = [];
  const seen = new Set();
  let token;
  for (;;) {
    const page = await fetchPage(token);
    items.push(...(page[member] || []));
    if (!page.nextToken) return items;
    if (seen.has(page.nextToken)) throw new Error('The service repeated a page token.');
    seen.add(page.nextToken);
    token = page.nextToken;
  }
}

// rememberToken keeps the first page tokenless and stores the token that
// opens page index+1.
export function rememberToken(tokens, index, next) {
  const out = tokens.slice(0, index + 1);
  if (next) out[index + 1] = next;
  return out;
}

export const isoTime = seconds => typeof seconds === 'number' && Number.isFinite(seconds) ? new Date(seconds * 1000).toISOString() : '';

// prettyDefinition indents a JSON definition for reading; text that is not
// JSON is shown as stored.
export function prettyDefinition(text) {
  try { return JSON.stringify(JSON.parse(text), null, 2); } catch { return text || ''; }
}

const empty = () => ({items: [], error: null, loading: false});

export function initialState() {
  return {
    apps: empty(), appId: '',
    versions: {...empty(), page: 0, tokens: [undefined], hasNext: false},
    version: 0, detail: {value: null, error: null, loading: false},
  };
}

// Controller owns the panel state. Every load records a generation and an
// AbortController per section; a result is applied only while its
// generation and the selection it was made for are still current.
export class Controller {
  constructor(request, region, onChange) {
    this.request = request;
    this.region = region;
    this.onChange = onChange;
    this.state = initialState();
    this.generation = {};
    this.aborts = {};
  }

  set(patch) {
    this.state = {...this.state, ...patch};
    this.onChange(this.state);
  }

  begin(section) {
    this.aborts[section]?.abort();
    const controller = new AbortController();
    this.aborts[section] = controller;
    this.generation[section] = (this.generation[section] || 0) + 1;
    const generation = this.generation[section];
    return {signal: controller.signal, live: () => this.generation[section] === generation};
  }

  cancel(...sections) {
    for (const section of sections) {
      this.aborts[section]?.abort();
      this.generation[section] = (this.generation[section] || 0) + 1;
    }
  }

  dispose() {
    this.cancel(...Object.keys(this.aborts));
  }

  async loadApps() {
    const run = this.begin('apps');
    this.set({apps: {items: this.state.apps.items, error: null, loading: true}});
    try {
      const items = await collectPages(token => call(this.request, this.region, 'GET', withToken('/applications', token), run.signal), 'applications');
      if (run.live()) this.set({apps: {items, error: null, loading: false}});
    } catch (error) {
      if (run.live()) this.set({apps: {items: [], error: error.message, loading: false}});
    }
  }

  async selectApp(appId) {
    this.cancel('versions', 'detail');
    const base = initialState();
    this.set({appId, versions: base.versions, version: 0, detail: base.detail});
    if (appId) await this.loadVersions(0);
  }

  async loadVersions(page) {
    const {appId} = this.state;
    if (!appId) return;
    const run = this.begin('versions');
    const tokens = page === 0 ? [undefined] : this.state.versions.tokens;
    this.set({versions: {...this.state.versions, error: null, loading: true}});
    try {
      const path = '/applications/' + encodeURIComponent(appId) + '/versions';
      const result = await call(this.request, this.region, 'GET', withToken(path, tokens[page], PAGE_SIZE), run.signal);
      if (!run.live() || this.state.appId !== appId) return;
      this.set({versions: {items: result.applicationVersions || [], error: null, loading: false, page, tokens: rememberToken(tokens, page, result.nextToken), hasNext: !!result.nextToken}});
    } catch (error) {
      if (!run.live() || this.state.appId !== appId) return;
      this.set({versions: {...this.state.versions, items: [], error: error.message, loading: false, hasNext: false}});
    }
  }

  async selectVersion(version) {
    const {appId} = this.state;
    const run = this.begin('detail');
    this.set({version, detail: {value: null, error: null, loading: !!version}});
    if (!appId || !version) return;
    try {
      const result = await call(this.request, this.region, 'GET', '/applications/' + encodeURIComponent(appId) + '/versions/' + version, run.signal);
      if (!run.live() || this.state.appId !== appId || this.state.version !== version) return;
      this.set({detail: {value: result, error: null, loading: false}});
    } catch (error) {
      if (!run.live() || this.state.appId !== appId || this.state.version !== version) return;
      this.set({detail: {value: null, error: error.message, loading: false}});
    }
  }
}
