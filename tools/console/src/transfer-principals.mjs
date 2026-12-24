// Native AWS Transfer Family calls for the service-managed users and the
// directory-group accesses of one stored server. Every row shown comes from a
// ListUsers or ListAccesses response and is checked against the server it was
// asked for before it is displayed.
export const transferPrincipalOperations = ['ListUsers', 'ListAccesses'];

const serverId = /^s-[0-9a-f]{17}$/;
// A server holds at most 10,000 users; with pages of 100 that is 100 pages.
const maxPages = 101;

// The server of a DescribeServer detail row, or null when the row is not a
// server of the selected Region that this panel can address.
export function transferServer(service, resource, detail, region) {
  if (service?.model !== 'transfer' || resource?.kind !== 'server' ||
      !transferPrincipalOperations.every(operation => service.operations?.includes(operation))) return null;
  const id = detail?.ServerId, arn = detail?.Arn;
  if (typeof id !== 'string' || !serverId.test(id) || typeof arn !== 'string') return null;
  const parts = arn.split(':');
  if (parts.length !== 6 || parts[0] !== 'arn' || parts[2] !== 'transfer' || parts[3] !== region || parts[5] !== 'server/' + id) return null;
  return {id, provider: typeof detail.IdentityProviderType === 'string' ? detail.IdentityProviderType : ''};
}

async function call(request, region, operation, input, signal) {
  const response = await request('/', {method: 'POST', signal, redirect: 'error',
    headers: {'Content-Type': 'application/x-amz-json-1.1', 'X-Simulator-Service': 'transfer', 'X-Simulator-Region': region,
      'X-Amz-Target': 'TransferService.' + operation},
    body: JSON.stringify(input)});
  let body;
  try { body = await response.json(); } catch { body = null; }
  // An API error is shown as the service reported it, not as a malformed list.
  if (response.ok === false) throw Error(typeof body?.Message === 'string' && body.Message ? body.Message : 'AWS Transfer Family returned HTTP ' + response.status + '.');
  return body;
}

const text = value => typeof value === 'string' ? value : '';

// One row of a ListUsers page.
export function userRow(item, server) {
  const name = item?.UserName, arn = item?.Arn;
  if (typeof name !== 'string' || !name || typeof arn !== 'string' || !arn.endsWith(':user/' + server.id + '/' + name) ||
      !Number.isInteger(item.SshPublicKeyCount) || item.SshPublicKeyCount < 0) throw Error('Invalid AWS Transfer Family user.');
  return {key: name, name, role: text(item.Role), home: text(item.HomeDirectory), type: text(item.HomeDirectoryType), keys: item.SshPublicKeyCount};
}

// The command that opens an SFTP session of a user, or '' while the server has
// no port. A user name never needs quoting in a shell.
export function sftpCommand(name, server, ports) {
  const open = ports.find(p => p.protocol === 'sftp' && p.resource.endsWith(':server/' + server.id));
  return open && /^\w[\w@.-]*$/.test(name) ? `sftp -P ${open.port} ${name}@${open.address}` : '';
}

// One row of a ListAccesses page.
export function accessRow(item) {
  const id = item?.ExternalId;
  if (typeof id !== 'string' || !/^S-1-[\d-]+$/.test(id)) throw Error('Invalid AWS Transfer Family access.');
  return {key: id, name: id, role: text(item.Role), home: text(item.HomeDirectory), type: text(item.HomeDirectoryType)};
}

// Reads every page of the users or accesses of a server, following each
// NextToken once.
export async function listPrincipals(request, region, server, kind, signal) {
  const operation = kind === 'access' ? 'ListAccesses' : 'ListUsers', member = kind === 'access' ? 'Accesses' : 'Users';
  const rows = [], tokens = new Set(), keys = new Set();
  let token;
  for (let page = 0; ; page++) {
    if (page === maxPages) throw Error('AWS Transfer Family returned more pages than a server can hold.');
    const output = await call(request, region, operation, token ? {ServerId: server.id, NextToken: token} : {ServerId: server.id}, signal);
    if (output?.ServerId !== server.id || !Array.isArray(output[member])) throw Error('Invalid AWS Transfer Family list.');
    for (const item of output[member]) {
      const row = kind === 'access' ? accessRow(item) : userRow(item, server);
      if (keys.has(row.key)) throw Error('AWS Transfer Family listed a row twice.');
      keys.add(row.key);
      rows.push(row);
    }
    token = output.NextToken;
    if (token === undefined || token === null) return rows;
    if (typeof token !== 'string' || !token || tokens.has(token) || !output[member].length) throw Error('Invalid AWS Transfer Family page token.');
    tokens.add(token);
  }
}

// Loads one list into its own state. A load that was aborted, because the
// server changed or the panel went away, never writes its result or its error.
export function loadPrincipals(request, region, server, kind, signal, set) {
  set({rows: [], error: '', loading: true});
  return listPrincipals(request, region, server, kind, signal)
    .then(rows => {if (!signal.aborted) set({rows, error: '', loading: false});})
    .catch(error => {if (!signal.aborted) set({rows: [], error: error.message, loading: false});});
}
