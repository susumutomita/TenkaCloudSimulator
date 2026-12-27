export const codeCatalystOperations = Object.freeze([
  'ListSpaces', 'GetSpace', 'ListProjects', 'CreateProject', 'GetProject',
  'UpdateProject', 'DeleteProject', 'ListWorkflows', 'GetWorkflow',
]);

export function codeCatalystAdvertised(capabilities) {
  const service = capabilities?.services?.codecatalyst;
  return !capabilities?.consoleScope && service?.console === true && Array.isArray(service.operations)
    && codeCatalystOperations.every(op => service.operations.includes(op));
}

export const validProjectName = value => value.length >= 3 && value.length <= 63
  && /^[a-zA-Z0-9]+(?:[-_. ][a-zA-Z0-9]+)*$/.test(value);
export const validDescription = value => value === '' || (value.length <= 200
  && /^[a-zA-Z0-9][-_a-zA-Z0-9.,;:/+=?&$% ]*$/.test(value));

const spaces = '/v1/spaces';
const quota = 100; // Per collection in the local provider.
const text = value => typeof value === 'string' && value.length > 0;
const name = value => text(value) && validProjectName(value) && !value.includes(' ');
const uuid = value => text(value) && /^[\da-f]{8}(?:-[\da-f]{4}){3}-[\da-f]{12}$/i.test(value);
const named = row => name(row?.name) && (row.displayName === undefined || text(row.displayName))
  && (row.description === undefined || typeof row.description === 'string');
const space = row => named(row) && text(row.regionName);
const workflow = row => uuid(row?.id) && text(row.name) && text(row.definition?.path)
  && text(row.sourceRepositoryName) && text(row.sourceBranchName)
  && ['ACTIVE', 'INVALID'].includes(row.status) && ['PARALLEL', 'QUEUED', 'SUPERSEDED'].includes(row.runMode)
  && [row.createdTime, row.lastUpdatedTime].every(value => text(value) && Number.isFinite(Date.parse(value)));

function check(condition) {
  if (!condition) throw Error('Invalid CodeCatalyst response.');
}

export function codeCatalystClient(request) {
  async function call(path, signal, method = 'GET', body) {
    const headers = {'X-Simulator-Service':'codecatalyst'};
    const options = {method, signal, headers, redirect:'error', mode:'same-origin'};
    if (body) {
      headers['Content-Type'] = 'application/json';
      options.body = JSON.stringify(body);
    }
    signal.throwIfAborted();
    const response = await request(path, options);
    signal.throwIfAborted();
    if (!response.ok) throw Object.assign(Error('CodeCatalyst request failed.'), {status:response.status});
    check(response.status === (method === 'PUT' ? 201 : 200));
    const result = await response.json();
    signal.throwIfAborted();
    return result;
  }

  // The picker and tables must never show a partial list as a complete one.
  async function list(path, valid, signal) {
    const rows = [], seen = new Set(), tokens = new Set();
    // ListWorkflows binds both pagination fields to the query string.
    const inQuery = valid === workflow;
    const params = path === spaces ? {} : {maxResults:quota};
    for (;;) {
      const url = inQuery ? path + '?' + new URLSearchParams(params) : path;
      const page = await call(url, signal, 'POST', inQuery ? {} : params);
      check(Array.isArray(page?.items) && rows.length + page.items.length <= quota);
      for (const row of page.items) {
        check(valid(row));
        const key = valid === workflow ? row.id : row.name;
        check(!seen.has(key));
        seen.add(key);
        rows.push(row);
      }
      if (page.nextToken === undefined) return rows;
      check(page.items.length && text(page.nextToken) && !tokens.has(page.nextToken) && rows.length < quota);
      tokens.add(page.nextToken);
      params.nextToken = page.nextToken;
    }
  }

  async function getSpace(spaceName, signal) {
    check(name(spaceName));
    const result = await call(spaces + '/' + spaceName, signal);
    check(space(result) && result.name === spaceName);
    return result;
  }

  function projects(spaceName) {
    check(name(spaceName));
    const path = spaces + '/' + spaceName + '/projects';
    async function project(projectName, signal, method, body) {
      if (method !== 'PUT') check(name(projectName));
      const result = await call(method === 'PUT' ? path : path + '/' + projectName, signal, method, body);
      check(named(result) && result.spaceName === spaceName && (method === 'PUT' || result.name === projectName));
      if (body) check((result.description ?? '') === body.description);
      if (method === 'PUT') check(result.displayName === body.displayName
        && result.name === body.displayName.toLowerCase().replaceAll(' ', '-'));
      return result;
    }
    function workflows(projectName) {
      check(name(projectName));
      return path + '/' + projectName + '/workflows';
    }
    return {
      list:signal => list(path, named, signal),
      get:(projectName, signal) => project(projectName, signal),
      create:(displayName, description, signal) => project('', signal, 'PUT', {displayName, description}),
      update:(projectName, description, signal) => project(projectName, signal, 'PATCH', {description}),
      remove:(projectName, signal) => project(projectName, signal, 'DELETE'),
      workflows:(projectName, signal) => list(workflows(projectName), workflow, signal),
      async workflow(projectName, id, signal) {
        check(uuid(id));
        const result = await call(workflows(projectName) + '/' + id, signal);
        check(workflow(result) && result.id === id && result.spaceName === spaceName && result.projectName === projectName);
        return result;
      },
    };
  }

  return {spaces:signal => list(spaces, space, signal), getSpace, projects};
}
