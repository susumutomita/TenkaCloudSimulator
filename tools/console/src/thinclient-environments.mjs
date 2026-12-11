// Pure helpers for the WorkSpaces Thin Client environments panel. Every value
// shown comes from a response of the simulator's own REST API and is checked
// against the Region it was asked for before it is displayed.
export const thinClientOperations = ['ListEnvironments', 'DeleteEnvironment'];

const environmentArn = /^arn:aws:thinclient:([a-z0-9-]+):([0-9]{12}):environment\/([a-z0-9]{9})$/;
const activationCode = /^[a-z]{2}[a-z0-9]{6}$/;
// A Region holds at most 50 environments (a simulator limit) and a page lists
// at most 50, so more than three pages means the answer is not trustworthy.
export const maxPages = 3;

export function thinClientService(service) {
  return service?.model === 'workspaces-thin-client' && thinClientOperations.every(operation => service.operations?.includes(operation));
}

// One table row per environment summary, ordered by name and then ID.
export function environmentRows(output, region) {
  if (!Array.isArray(output?.environments)) throw Error('Invalid Thin Client environment list.');
  return output.environments.map(item => {
    const m = environmentArn.exec(item?.arn);
    if (!m || m[1] !== region || item.id !== m[3]) throw Error('Thin Client returned an environment of another Region.');
    // Environments stored before activation codes were issued have none.
    const code = item.activationCode === undefined ? '' : item.activationCode;
    if (code !== '' && !activationCode.test(code)) throw Error('Thin Client returned an invalid activation code.');
    const created = typeof item.createdAt === 'number' ? new Date(item.createdAt * 1000).toISOString() : '';
    return {key: item.arn, id: item.id, arn: item.arn, name: typeof item.name === 'string' ? item.name : '', code,
      desktopType: typeof item.desktopType === 'string' ? item.desktopType : '', updateMode: typeof item.softwareSetUpdateMode === 'string' ? item.softwareSetUpdateMode : '',
      created};
  }).sort((a, b) => a.name.localeCompare(b.name) || a.id.localeCompare(b.id));
}

// An answer with no body (HTTP 204, or 200 with nothing) is an empty result.
// An error is shown as the service reported it.
export async function readAnswer(response) {
  const text = await response.text();
  let body = {};
  if (text.trim()) {
    try { body = JSON.parse(text); } catch { body = null; }
  }
  if (response.ok === false) {
    throw Error(typeof body?.message === 'string' && body.message ? body.message : 'Thin Client returned HTTP ' + response.status + '.');
  }
  if (body === null || typeof body !== 'object' || Array.isArray(body)) throw Error('Thin Client returned an unreadable answer.');
  return body;
}

export function nextToken(output, seen) {
  const token = output?.nextToken;
  if (token === undefined || token === null) return '';
  if (typeof token !== 'string' || !token || seen.has(token)) throw Error('Invalid Thin Client page token.');
  seen.add(token);
  return token;
}

// listEnvironments follows every page: the first request has no token and
// each later one sends the token the previous page returned.
export async function listEnvironments(get, region) {
  const rows = [], seen = new Set();
  let token = '';
  for (let page = 0; ; page++) {
    if (page === maxPages) throw Error('Thin Client returned more pages than a Region can hold.');
    const output = await get('/environments?maxResults=50' + (token ? '&nextToken=' + encodeURIComponent(token) : ''));
    rows.push(...environmentRows(output, region));
    token = nextToken(output, seen);
    if (!token) return rows.sort((a, b) => a.name.localeCompare(b.name) || a.id.localeCompare(b.id));
  }
}
