// Pure helpers for the Amazon Cloud Directory panel: directories, and the
// object graph of the selected directory browsed by path.
const base = '/amazonclouddirectory/2017-01-11';

// Method and path of each operation the panel calls (the official REST routes).
export const cloudDirectoryRoutes = {
  ListDirectories: ['POST', '/directory/list'],
  ListPublishedSchemaArns: ['POST', '/schema/published'],
  CreateDirectory: ['PUT', '/directory/create'],
  EnableDirectory: ['PUT', '/directory/enable'],
  DisableDirectory: ['PUT', '/directory/disable'],
  ListObjectChildren: ['POST', '/object/children'],
  GetObjectInformation: ['POST', '/object/information'],
  ListObjectAttributes: ['POST', '/object/attributes'],
  ListObjectParentPaths: ['POST', '/object/parentpaths'],
};

// Operations whose directory or schema ARN travels in x-amz-data-partition.
const partitioned = {CreateDirectory: 'SchemaArn', EnableDirectory: 'DirectoryArn', DisableDirectory: 'DirectoryArn',
  ListObjectChildren: 'DirectoryArn', GetObjectInformation: 'DirectoryArn', ListObjectAttributes: 'DirectoryArn', ListObjectParentPaths: 'DirectoryArn'};

const maxPages = 200;

export function cloudDirectoryPanel(service) {
  return service?.model === 'clouddirectory' && Object.keys(cloudDirectoryRoutes).every(operation => service.operations?.includes(operation));
}

// An empty body (HTTP 200 or 204 without content) is an empty answer; a body
// that is not a JSON object is marked so the caller reports the status.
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
  return (body && !body.unreadable && (body.Message || body.message)) || 'HTTP ' + status;
}

export async function cloudDirectoryCall(request, region, operation, input, signal) {
  const [method, path] = cloudDirectoryRoutes[operation];
  const body = {...(input ?? {})};
  const headers = {'Content-Type': 'application/json', 'X-Simulator-Service': 'clouddirectory', 'X-Simulator-Region': region};
  const member = partitioned[operation];
  if (member) {
    headers['x-amz-data-partition'] = body[member];
    delete body[member];
  }
  const response = await request(base + path, {method, signal, redirect: 'error', headers, body: JSON.stringify(body)});
  const answer = readBody(await response.text());
  if (!response.ok || answer.unreadable) throw Error(errorMessage(response.status, answer));
  return answer;
}

// Follows NextToken until it is absent: the first request carries no token
// and each later one the token the previous page returned. pick returns the
// page's items; items of a map page are merged.
export async function collectPages(fetchPage, pick) {
  let items;
  let token;
  for (let page = 0; page < maxPages; page++) {
    const result = await fetchPage(token);
    const got = pick(result);
    items = Array.isArray(got) ? [...(items ?? []), ...got] : {...(items ?? {}), ...(got ?? {})};
    token = result.NextToken;
    if (!token) return {items, truncated: false};
  }
  return {items, truncated: true};
}

export function directoryRows(directories) {
  return directories.map(d => ({arn: d.DirectoryArn, name: d.Name, state: d.State, created: d.CreationDateTime}))
    .sort((a, b) => a.name.localeCompare(b.name) || a.arn.localeCompare(b.arn));
}

export function childPath(path, link) {
  return path === '/' ? '/' + link : path + '/' + link;
}

export function parentPath(path) {
  const cut = path.lastIndexOf('/');
  return cut <= 0 ? '/' : path.slice(0, cut);
}

export function childRows(children) {
  return Object.entries(children ?? {}).map(([link, id]) => ({link, id})).sort((a, b) => a.link.localeCompare(b.link));
}

export function valueText(value) {
  if (!value) return '';
  if ('StringValue' in value) return value.StringValue;
  if ('NumberValue' in value) return value.NumberValue;
  if ('BooleanValue' in value) return String(value.BooleanValue);
  if ('DatetimeValue' in value) return formatTime(value.DatetimeValue);
  if ('BinaryValue' in value) return 'base64:' + value.BinaryValue;
  return '';
}

export function attributeRows(attributes) {
  return (attributes ?? []).map(a => ({key: a.Key.FacetName + '.' + a.Key.Name, facet: a.Key.FacetName, name: a.Key.Name, value: valueText(a.Value)}));
}

export function formatTime(seconds) {
  return seconds === undefined || seconds === null ? '' : new Date(Number(seconds) * 1000).toISOString();
}

// latestOnly gives each load its own AbortController and aborts the one
// before it, so an answer for an earlier selection is never shown.
export function latestOnly() {
  let controller;
  return {
    start() {
      controller?.abort();
      const mine = new AbortController();
      controller = mine;
      return {signal: mine.signal, current: () => controller === mine && !mine.signal.aborted};
    },
    stop() { controller?.abort(); controller = undefined; },
  };
}
