const endpoint = '/_simulator/providers/gcp/sqladmin/v1';
const identifier = /^[a-z](?:[a-z0-9-]{0,61}[a-z0-9])?$/;

// Discovery is presentation only. The service checks its owner on every request.
export function cloudSQLScope(value) {
  return value?.console === true && value.endpoint === endpoint && value.reference === '/_simulator/docs/gcp-cloudsql.html'
    && typeof value.project === 'string' && identifier.test(value.project)
    && Array.isArray(value.regions) && value.regions.length > 0
    && value.regions.every(region => typeof region === 'string' && identifier.test(region)) ? value : null;
}

// Each version of the create form with a machine type of its default edition.
export const versions = [
  ['POSTGRES_18', 'db-perf-optimized-N-2'], ['POSTGRES_17', 'db-perf-optimized-N-2'], ['POSTGRES_16', 'db-perf-optimized-N-2'], ['POSTGRES_15', 'db-custom-1-3840'],
  ['MYSQL_8_4', 'db-perf-optimized-N-2'], ['MYSQL_8_0', 'db-custom-1-3840']];
export const tierOf = version => versions.find(([name]) => name === version)[1];
export const isMySQL = instance => instance.databaseVersion.startsWith('MYSQL_');

export function cloudSQL(request, scope) {
  const project = endpoint + '/projects/' + scope.project;
  const at = (...parts) => project + '/instances' + parts.map(part => '/' + encodeURIComponent(part)).join('');
  async function call(path, signal, method = 'GET', body) {
    const response = await request(path, {method, signal, redirect: 'error',
      ...(body && {headers: {'Content-Type': 'application/json'}, body: JSON.stringify(body)})});
    return response.json();
  }
  const items = async (path, signal) => (await call(path, signal)).items;
  return {
    list: signal => items(at(), signal), // One page holds every instance that the simulator stores.
    async get(name, signal) {
      return {instance: await call(at(name), signal), databases: await items(at(name, 'databases'), signal), users: await items(at(name, 'users'), signal),
        operations: await items(project + '/operations?maxResults=50&instance=' + encodeURIComponent(name), signal)};
    },
    create: ({name, region, databaseVersion, tier}, signal) => call(at(), signal, 'POST', {name, region, databaseVersion, settings: {tier}}),
    remove: (name, signal) => call(at(name), signal, 'DELETE'),
    createDatabase: (name, database, signal) => call(at(name, 'databases'), signal, 'POST', {name: database}),
    removeDatabase: (name, database, signal) => call(at(name, 'databases', database), signal, 'DELETE'),
    createUser: (name, user, signal) => call(at(name, 'users'), signal, 'POST', user),
    removeUser: (name, user, signal) => call(at(name, 'users') + '?' + new URLSearchParams({name: user.name, host: user.host}), signal, 'DELETE'),
  };
}
