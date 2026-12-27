const endpoint = '/_simulator/providers/gcp/telcoautomation/v1';
const project = /^[a-z][a-z0-9-]{4,28}[a-z0-9]$/;
const identifier = /^[a-z](?:[a-z0-9-]{0,61}[a-z0-9])?$/;
const revision = /^(?:[1-9]|1[0-9]|20)$/;
const states = ['DRAFT', 'PROPOSED', 'APPROVED'];
const file = 'config.yaml';
export const validBlueprintId = id => typeof id === 'string' && identifier.test(id);
export const fileBytes = content => new TextEncoder().encode(content).length;
export const maxFileBytes = 16 * 1024;

export function telcoScope(value) {
  if (value?.endpoint !== endpoint || value.reference !== '/_simulator/docs/gcp-telco-automation.html'
      || typeof value.project !== 'string' || !project.test(value.project)
      || value.cluster !== 'lab' || value.source !== 'local-example') return null;
  const {regions} = value;
  return Array.isArray(regions) && regions.length > 0 && new Set(regions).size === regions.length
    && regions.every(region => region === 'us-central1' || region === 'europe-west1') ? value : null;
}

export function telcoCapabilitiesForPrincipal(session, epoch, principal, discovered) {
  if (!session || epoch === 0) return session;
  const current = discovered?.epoch === epoch && discovered.principal === principal;
  return {...session, gcpTelcoAutomation: current ? discovered.telco : undefined};
}

// Build every request under the discovered project. Resource names in responses
// are checked against that scope and never used as URLs.
export function telcoClient(request, scope, region) {
  if (!telcoScope(scope)?.regions.includes(region)) throw Error('Invalid Telco Automation scope.');
  const location = 'projects/' + scope.project + '/locations/' + region;
  const collection = location + '/orchestrationClusters/' + scope.cluster + '/blueprints';
  const prefix = collection + '/';
  const check = valid => { if (!valid) throw Error('Invalid blueprint or revision.'); };
  const target = (id, version) => {
    check(validBlueprintId(id));
    if (version === undefined) return prefix + id;
    check(typeof version === 'string' && revision.test(version));
    return prefix + id + '@' + version;
  };
  async function call(path, signal, method = 'GET', body) {
    signal.throwIfAborted();
    const response = await request(endpoint + '/' + path, {method, signal, redirect:'error', cache:'no-store',
      ...(body && {headers:{'Content-Type':'application/json'}, body:JSON.stringify(body)})});
    signal.throwIfAborted();
    if (!response.ok) throw Object.assign(Error('Request refused.'), {status:response.status});
    const data = await response.json();
    signal.throwIfAborted();
    return data;
  }
  async function source(signal) {
    const path = location + '/publicBlueprints/' + scope.source;
    const row = await call(path, signal);
    check(row?.name === path && typeof row.displayName === 'string' && row.displayName.length > 0);
    return row.displayName;
  }
  function verify(row, name) {
    check(row?.name === name && row.sourceBlueprint === scope.source && states.includes(row.approvalState));
    check(row.displayName === undefined || typeof row.displayName === 'string');
    if (row.approvalState === 'APPROVED') check(typeof row.revisionId === 'string' && revision.test(row.revisionId));
  }
  async function list(signal, id) {
    // Local quotas are 50 blueprints and 20 revisions. Refuse an incomplete view.
    const history = id !== undefined;
    const path = history ? target(id) + ':listRevisions' : collection;
    const data = await call(path + '?pageSize=100', signal);
    check(!data?.nextPageToken && Array.isArray(data?.blueprints) && data.blueprints.length <= (history ? 20 : 50));
    const seen = new Set();
    return data.blueprints.map(row => {
      const key = history ? row?.revisionId : row?.name?.slice(prefix.length);
      check(!seen.has(key));
      seen.add(key);
      if (history) check(row?.approvalState === 'APPROVED' && key !== undefined);
      verify(row, history ? target(id, key) : target(key));
      return {id:key, state:row.approvalState, displayName:row.displayName};
    });
  }
  async function get(id, signal, version) {
    const name = target(id, version);
    const row = await call(name + '?view=BLUEPRINT_VIEW_FULL', signal);
    verify(row, name);
    if (version) check(row.approvalState === 'APPROVED' && row.revisionId === version);
    const files = row.files;
    check(Array.isArray(files) && files.length === 1 && files[0]?.path === file && !files[0].deleted
      && files[0].editable === true && typeof files[0].content === 'string' && fileBytes(files[0].content) <= maxFileBytes);
    return {id, state:row.approvalState, displayName:row.displayName, revision:row.revisionId, content:files[0].content};
  }
  async function change(action, id, signal, {content, displayName} = {}) {
    const name = target(id);
    let row;
    if (action === 'delete') {
      const result = await call(name, signal, 'DELETE');
      check(result && typeof result === 'object' && !Array.isArray(result) && !Object.keys(result).length);
      return;
    }
    if (action === 'create') {
      row = await call(collection + '?blueprintId=' + id, signal, 'POST',
        {sourceBlueprint:scope.source, ...(displayName && {displayName})});
    } else if (action === 'save') {
      check(typeof content === 'string' && !content.includes('\0') && fileBytes(content) <= maxFileBytes);
      row = await call(name + '?updateMask=files', signal, 'PATCH', {files:[{path:file, content}]});
    } else {
      check(['propose','reject','approve'].includes(action));
      row = await call(name + ':' + action, signal, 'POST', {});
    }
    verify(row, name);
    check(row.approvalState === (action === 'approve' ? 'APPROVED' : action === 'propose' ? 'PROPOSED' : 'DRAFT'));
    return row.approvalState;
  }
  return {source, list, get, change};
}
