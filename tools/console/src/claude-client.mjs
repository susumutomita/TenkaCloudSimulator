const service = 'aws-external-anthropic';
const workspaces = '/v1/organizations/workspaces';
const pageSize = 10;
const modelLimit = 32; // The shared Bedrock Runtime mapping limit.

export const claudeOperations = Object.freeze([
  'GET ' + workspaces, 'POST ' + workspaces, 'GET ' + workspaces + '/{id}',
  'POST ' + workspaces + '/{id}', 'POST ' + workspaces + '/{id}/archive', 'GET /v1/models',
]);

export function claudeAdvertised(capabilities) {
  const scope = capabilities?.services?.[service];
  return !capabilities?.consoleScope && scope?.console === true && Array.isArray(scope.operations)
    && claudeOperations.every(op => scope.operations.includes(op));
}

const invalid = () => Error('Invalid Claude Platform on AWS response.');
const text = value => typeof value === 'string' && value.length > 0;
const workspaceID = id => text(id) && /^wrkspc_[a-zA-Z0-9]{1,64}$/.test(id);
const timestamp = value => text(value) && Number.isFinite(Date.parse(value));
const workspace = row => row?.type === 'workspace' && workspaceID(row.id) && text(row.name)
  && timestamp(row.created_at) && (row.archived_at === null || timestamp(row.archived_at))
  && text(row.display_color) && /^#[a-fA-F0-9]{6}$/.test(row.display_color)
  && row.tags !== null && typeof row.tags === 'object' && !Array.isArray(row.tags)
  && Object.values(row.tags).every(value => typeof value === 'string');
const model = row => row?.type === 'model' && text(row.id) && text(row.display_name);

function checkedID(id) {
  if (!workspaceID(id)) throw Error('Invalid workspace ID.');
  return id;
}

function page(result, limit, valid) {
  const rows = result?.data;
  if (!Array.isArray(rows) || rows.length > limit || !rows.every(valid)
      || typeof result.has_more !== 'boolean' || (result.has_more && !rows.length)
      || result.first_id !== (rows[0]?.id ?? null) || result.last_id !== (rows.at(-1)?.id ?? null)
      || new Set(rows.map(row => row.id)).size !== rows.length) throw invalid();
  return {rows, next: result.has_more ? result.last_id : ''};
}

// The shared request helper throws on HTTP errors. Do not forward the raw
// response, which could include workspace data or an entire non-JSON body.
function failure(status) {
  const http = Number.isInteger(status) && status >= 400 && status < 600 ? status : 0;
  const message = http ? 'Claude Platform on AWS (HTTP ' + http + ')' : 'Could not reach Claude Platform on AWS.';
  return Object.assign(Error(message), {status: http, rejected: http >= 400 && http < 500});
}

export function claudeClient(request, region) {
  async function call(path, signal, {method = 'GET', body, workspaceId} = {}) {
    signal.throwIfAborted();
    const headers = {'X-Simulator-Service': service, 'X-Simulator-Region': region, 'Anthropic-Version': '2026-10-21'};
    if (workspaceId) headers['Anthropic-Workspace-Id'] = workspaceId;
    const options = {method, signal, headers, redirect: 'error', mode: 'same-origin'};
    if (body !== undefined) {
      headers['Content-Type'] = 'application/json';
      options.body = JSON.stringify(body);
    }
    let response;
    try { response = await request(path, options); }
    catch (error) {
      signal.throwIfAborted();
      throw failure(error?.status);
    }
    signal.throwIfAborted();
    if (!response.ok) throw failure(response.status);
    const data = await response.json().catch(() => null);
    signal.throwIfAborted();
    return data;
  }

  async function readOne(path, id, signal, options) {
    const item = await call(path, signal, options);
    if (!workspace(item) || (id && item.id !== id)) throw invalid();
    const changes = options?.body;
    if (changes) {
      if (item.archived_at || (changes.name !== undefined && item.name !== changes.name)
          || (changes.display_color !== undefined && item.display_color !== changes.display_color)) throw invalid();
      for (const [key, value] of Object.entries(changes.tags ?? {})) {
        if (value === null ? Object.hasOwn(item.tags, key) : item.tags[key] !== value) throw invalid();
      }
    }
    return item;
  }

  return {
    async list({after = '', archived = false, includeDefault = false}, signal) {
      const query = new URLSearchParams({limit: pageSize});
      if (after) query.set('after_id', checkedID(after));
      if (archived) query.set('include_archived', 'true');
      if (includeDefault) query.set('include_default', 'true');
      const result = page(await call(workspaces + '?' + query, signal), pageSize, workspace);
      if (result.rows.some(row => row.id === after || (!archived && row.archived_at))) throw invalid();
      return result;
    },
    async retrieve(id, signal) {
      return readOne(workspaces + '/' + checkedID(id), id, signal);
    },
    async create(input, signal) {
      return readOne(workspaces, '', signal, {method: 'POST', body: input});
    },
    async update(id, changes, signal) {
      return readOne(workspaces + '/' + checkedID(id), id, signal, {method: 'POST', body: changes});
    },
    async archive(id, signal) {
      const item = await readOne(workspaces + '/' + checkedID(id) + '/archive', id, signal, {method: 'POST'});
      if (!item.archived_at) throw invalid();
      return item;
    },
    async models(id, signal) {
      const result = page(await call('/v1/models?limit=' + modelLimit, signal, {workspaceId: checkedID(id)}), modelLimit, model);
      if (result.next) throw invalid();
      return result.rows;
    },
  };
}
