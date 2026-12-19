// Native AWS Transform MGN calls behind the source server and import panel.
// Source servers come only from inventory imports; nothing replicates or
// launches, so the panel offers imports, disconnect, archive and delete.
export const mgnOperations = ['DescribeSourceServers', 'StartImport', 'ListImports', 'ListImportErrors', 'DisconnectFromService', 'MarkAsArchived', 'DeleteSourceServer'];
const maxPages = 50;
const bucketPattern = /^[a-zA-Z0-9.\-_]{1,255}$/;

// Whether the selected service is the one this panel drives.
export function mgnPanel(service) {
  return service?.model === 'mgn' && mgnOperations.every(operation => service.operations?.includes(operation));
}

// An empty body (HTTP 204) is a valid answer; a body that is not a JSON
// object is marked so the caller reports the status.
export function readBody(text) {
  if (!text || !text.trim()) return {};
  try {
    const body = JSON.parse(text);
    return body && typeof body === 'object' && !Array.isArray(body) ? body : {unreadable: true};
  } catch {
    return {unreadable: true};
  }
}

export function errorMessage(status, body) {
  const message = body && !body.unreadable && (body.message || body.Message);
  const code = body && !body.unreadable && String(body.__type || '').split('#').pop();
  return (code ? code + ' (HTTP ' + status + ')' : 'HTTP ' + status) + (message ? ': ' + message : '');
}

// One MGN operation (REST JSON, POST /<Operation>), returning its output.
export async function mgnCall(request, region, operation, input, signal) {
  const response = await request('/' + operation, {method: 'POST', signal, redirect: 'error', body: JSON.stringify(input ?? {}),
    headers: {'Content-Type': 'application/json', 'X-Simulator-Service': 'mgn', 'X-Simulator-Region': region}});
  const body = readBody(await response.text());
  // REST JSON names the exception in X-Amzn-ErrorType; the body may not.
  const header = response.headers?.get?.('x-amzn-errortype');
  if (header && !body.unreadable && !body.__type) body.__type = header.split(':')[0];
  if (!response.ok || body.unreadable) throw Error(errorMessage(response.status, body));
  return body;
}

// Follows nextToken until the list ends; a token seen twice is refused so a
// faulty server cannot loop the console.
export async function mgnList(request, region, operation, input, signal) {
  const items = [], seen = new Set();
  let token;
  for (let page = 0; page < maxPages; page++) {
    const output = await mgnCall(request, region, operation, token ? {...input, nextToken: token} : input, signal);
    if (!Array.isArray(output.items)) throw Error('Unexpected ' + operation + ' response.');
    items.push(...output.items);
    token = output.nextToken;
    if (!token) return items;
    if (seen.has(token)) throw Error(operation + ' repeated a page token.');
    seen.add(token);
  }
  throw Error(operation + ' did not finish within ' + maxPages + ' pages.');
}

// The import form: a bucket and a .csv key, checked before any request.
export function importSource(bucket, key) {
  const b = String(bucket ?? '').trim(), k = String(key ?? '').trim();
  if (!bucketPattern.test(b)) throw Error('Enter an S3 bucket name.');
  if (!k.endsWith('.csv') || k.length > 1024) throw Error('Enter the key of a .csv object.');
  return {s3Bucket: b, s3Key: k};
}

// Server actions the panel offers for a server, by lifecycle state.
export function serverActions(server) {
  if (!server) return [];
  const state = server.lifeCycle?.state;
  const actions = [];
  if (!server.isArchived && state !== 'DISCONNECTED') actions.push('DisconnectFromService');
  if (!server.isArchived && (state === 'DISCONNECTED' || state === 'CUTOVER')) actions.push('MarkAsArchived');
  actions.push('DeleteSourceServer');
  return actions;
}

// runAction performs one action for a panel section. The section's error is
// cleared when the action starts and set when it fails; the reload that
// follows never clears it, so a refusal stays visible after the reread.
export async function runAction({setError, setBusy, perform, reload}) {
  setError('');
  setBusy(true);
  try {
    await perform();
  } catch (error) {
    setError(error.message);
  } finally {
    setBusy(false);
  }
  await reload();
}

export function serverRows(servers) {
  return servers.map(s => ({
    id: s.sourceServerID, name: s.userProvidedID || '-', state: s.lifeCycle?.state || '-', application: s.applicationID || '-',
    archived: s.isArchived === true, raw: s,
  }));
}

export function importRows(imports) {
  return imports.map(i => ({
    id: i.importID, status: i.status || '-', source: i.s3BucketSource ? 's3://' + i.s3BucketSource.s3Bucket + '/' + i.s3BucketSource.s3Key : '-',
    created: i.summary?.servers?.createdCount ?? 0, modified: i.summary?.servers?.modifiedCount ?? 0,
  }));
}
