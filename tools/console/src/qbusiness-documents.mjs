// Amazon Q Business documents and retrieval: pure request helpers and a
// controller that keeps each section's state, so a response for an earlier
// selection never lands under a later one.

export const PAGE_SIZE = 25;
export const SEARCH_SIZE = 10;
export const CONTENT_TYPES = ['PLAIN_TEXT', 'MD', 'CSV', 'JSON'];
export const OPERATIONS = ['ListApplications', 'ListIndices', 'ListRetrievers', 'ListDocuments', 'BatchPutDocument', 'BatchDeleteDocument', 'SearchRelevantContent'];

export function parseBody(text) {
  return text && text.trim() ? JSON.parse(text) : {};
}

// call sends one rest-json request and returns the decoded body, or throws
// the service message. An empty body (for example 204) is an empty object.
export async function call(request, region, method, path, body, signal) {
  const options = {method, signal, headers: {'X-Simulator-Service': 'qbusiness', 'X-Simulator-Region': region}};
  if (body !== undefined) {
    options.headers['Content-Type'] = 'application/json';
    options.body = JSON.stringify(body);
  }
  const response = await request(path, options);
  const text = await response.text();
  let result;
  try { result = parseBody(text); } catch { result = {}; }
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

export function encodeText(text) {
  const bytes = new TextEncoder().encode(text);
  let binary = '';
  for (const b of bytes) binary += String.fromCharCode(b);
  return btoa(binary);
}

// putBody builds the BatchPutDocument input for one document, refusing what
// the simulator refuses before anything is sent.
export function putBody(form) {
  const id = (form.id || '').trim();
  if (!id) return {error: 'documentId'};
  if (!CONTENT_TYPES.includes(form.contentType)) return {error: 'contentType'};
  const doc = {id, contentType: form.contentType, content: {blob: encodeText(form.text || '')}};
  if (form.title && form.title.trim()) doc.title = form.title.trim();
  const uri = (form.uri || '').trim();
  if (uri) {
    if (!/^(https?|ftp|file):\/\/\S*$/.test(uri)) return {error: 'uri'};
    doc.attributes = [{name: '_source_uri', value: {stringValue: uri}}];
  }
  return {body: {documents: [doc]}};
}

export function searchBody(retrieverId, query, token) {
  const body = {queryText: query, contentSource: {retriever: {retrieverId}}, maxResults: SEARCH_SIZE};
  if (token) body.nextToken = token;
  return body;
}

export function resultRows(content) {
  return (content || []).map((item, i) => ({
    key: i + ':' + item.documentId, documentId: item.documentId, title: item.documentTitle || '', uri: item.documentUri || '', content: item.content || '',
  }));
}

export const isoTime = seconds => typeof seconds === 'number' && Number.isFinite(seconds) ? new Date(seconds * 1000).toISOString() : '';

const empty = () => ({items: [], error: null, loading: false});

export function initialState() {
  return {
    apps: empty(), appId: '', indexes: empty(), indexId: '', retrievers: empty(), retrieverId: '',
    docs: {...empty(), page: 0, tokens: [undefined], hasNext: false},
    search: {...empty(), query: '', page: 0, tokens: [undefined], hasNext: false},
    write: {error: null, message: null, busy: false},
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
      const items = await collectPages(token => call(this.request, this.region, 'GET', withToken('/applications', token), undefined, run.signal), 'applications');
      if (run.live()) this.set({apps: {items, error: null, loading: false}});
    } catch (error) {
      if (run.live()) this.set({apps: {items: [], error: error.message, loading: false}});
    }
  }

  async selectApp(appId) {
    this.cancel('docs', 'search', 'write');
    const run = this.begin('children');
    const base = initialState();
    this.set({appId, indexId: '', retrieverId: '', indexes: {...empty(), loading: !!appId}, retrievers: {...empty(), loading: !!appId},
      docs: base.docs, search: base.search, write: base.write});
    if (!appId) return;
    const path = '/applications/' + encodeURIComponent(appId);
    const load = (suffix, member) => collectPages(token => call(this.request, this.region, 'GET', withToken(path + suffix, token), undefined, run.signal), member);
    const [indexes, retrievers] = await Promise.allSettled([load('/indices', 'indices'), load('/retrievers', 'retrievers')]);
    if (!run.live() || this.state.appId !== appId) return;
    const section = result => result.status === 'fulfilled' ? {items: result.value, error: null, loading: false} : {items: [], error: result.reason.message, loading: false};
    this.set({indexes: section(indexes), retrievers: section(retrievers)});
  }

  async selectIndex(indexId) {
    this.cancel('write');
    const base = initialState();
    this.set({indexId, docs: base.docs, write: base.write});
    if (indexId) await this.loadDocuments(0);
    else this.cancel('docs');
  }

  selectRetriever(retrieverId) {
    this.cancel('search');
    this.set({retrieverId, search: initialState().search});
  }

  async loadDocuments(page) {
    const {appId, indexId} = this.state;
    if (!appId || !indexId) return;
    const run = this.begin('docs');
    const tokens = page === 0 ? [undefined] : this.state.docs.tokens;
    this.set({docs: {...this.state.docs, error: null, loading: true}});
    try {
      const path = '/applications/' + encodeURIComponent(appId) + '/index/' + encodeURIComponent(indexId) + '/documents';
      const result = await call(this.request, this.region, 'GET', withToken(path, tokens[page], PAGE_SIZE), undefined, run.signal);
      if (!run.live() || this.state.appId !== appId || this.state.indexId !== indexId) return;
      this.set({docs: {items: result.documentDetailList || [], error: null, loading: false, page, tokens: rememberToken(tokens, page, result.nextToken), hasNext: !!result.nextToken}});
    } catch (error) {
      if (!run.live() || this.state.appId !== appId || this.state.indexId !== indexId) return;
      this.set({docs: {...this.state.docs, items: [], error: error.message, loading: false, hasNext: false}});
    }
  }

  async write(build, success) {
    const {appId, indexId} = this.state;
    if (!appId || !indexId || this.state.write.busy) return false;
    const run = this.begin('write');
    this.set({write: {error: null, message: null, busy: true}});
    try {
      const path = '/applications/' + encodeURIComponent(appId) + '/indices/' + encodeURIComponent(indexId) + '/documents';
      const result = await call(this.request, this.region, 'POST', path + build.suffix, build.body, run.signal);
      if (!run.live() || this.state.appId !== appId || this.state.indexId !== indexId) return false;
      const failed = (result.failedDocuments || []).map(f => f.id + ': ' + (f.error?.errorMessage || f.error?.errorCode || ''));
      this.set({write: {error: failed.length ? failed.join('; ') : null, message: failed.length ? null : success, busy: false}});
      await this.loadDocuments(0);
      return failed.length === 0;
    } catch (error) {
      if (run.live() && this.state.appId === appId && this.state.indexId === indexId) this.set({write: {error: error.message, message: null, busy: false}});
      return false;
    }
  }

  putDocument(form, success) {
    const built = putBody(form);
    if (built.error) {
      this.set({write: {error: built.error, message: null, busy: false}});
      return Promise.resolve(false);
    }
    return this.write({suffix: '', body: built.body}, success);
  }

  deleteDocument(documentId, success) {
    return this.write({suffix: '/delete', body: {documents: [{documentId}]}}, success);
  }

  // search runs a new query from its first page, or turns the page of the
  // query already shown.
  async search(query, page = 0) {
    const {appId, retrieverId} = this.state;
    if (!appId || !retrieverId) return;
    const run = this.begin('search');
    const tokens = page === 0 ? [undefined] : this.state.search.tokens;
    this.set({search: {...this.state.search, error: null, loading: true, query}});
    const done = patch => {
      if (run.live() && this.state.appId === appId && this.state.retrieverId === retrieverId) this.set({search: {...this.state.search, loading: false, query, ...patch}});
    };
    try {
      const result = await call(this.request, this.region, 'POST', '/applications/' + encodeURIComponent(appId) + '/relevant-content', searchBody(retrieverId, query, tokens[page]), run.signal);
      done({items: resultRows(result.relevantContent), error: null, page, tokens: rememberToken(tokens, page, result.nextToken), hasNext: !!result.nextToken});
    } catch (error) {
      done({items: [], error: error.message, hasNext: false});
    }
  }
}
