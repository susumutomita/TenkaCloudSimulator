const admin = '/_simulator/providers/gcp/bigtableadmin/v2/', data = '/_simulator/providers/gcp/bigtable/v2/';
const identifier = /^[a-z](?:[a-z0-9-]{0,61}[a-z0-9])?$/;

// Discovery is presentation only. The service checks its owner on every request.
export function bigtableScope(value) {
  return value?.console === true && value.endpoint === admin && value.dataEndpoint === data && value.reference === '/_simulator/docs/gcp-bigtable.html'
    && typeof value.project === 'string' && identifier.test(value.project)
    && Array.isArray(value.zones) && value.zones.length > 0
    && value.zones.every(zone => typeof zone === 'string' && identifier.test(zone)) ? value : null;
}

export const lastPart = name => name.split('/').pop();

// Row keys, qualifiers and values are bytes, which the API writes in base64.
const base64 = bytes => btoa(Array.from(bytes, byte => String.fromCharCode(byte)).join(''));
const bytesOf = text => new TextEncoder().encode(text);
export const encode = text => base64(bytesOf(text));

// decode shows bytes as text, or in hexadecimal if they are not readable text.
export function decode(value = '') {
  const bytes = Uint8Array.from(atob(value), character => character.charCodeAt(0));
  try {
    const text = new TextDecoder('utf-8', {fatal: true, ignoreBOM: true}).decode(bytes);
    if (!/[\p{Cc}\p{Cf}]/u.test(text.replace(/[\t\n\r]/g, ''))) return text;
  } catch { /* The bytes are not UTF-8. */ }
  return '0x' + Array.from(bytes, byte => byte.toString(16).padStart(2, '0')).join('');
}

// prefixRange is the range of the row keys that begin with a text. UTF-8 has
// no byte 0xff, so the last byte can always be one higher.
export function prefixRange(prefix) {
  const end = bytesOf(prefix);
  end[end.length - 1]++;
  return {startKeyClosed: encode(prefix), endKeyOpen: base64(end)};
}

// A caller can choose timestamps that no Date holds.
function timeOf(micros) {
  const date = new Date(Number(micros) / 1000);
  return Number.isNaN(date.getTime()) ? micros + ' µs' : date.toISOString();
}

export const pageRows = 50;

// cellsOf makes one item of each cell in the replies of readRows.
export const cellsOf = replies => replies.flatMap(({chunks}) => chunks.map(chunk => ({
  id: [chunks[0].rowKey, chunk.familyName, chunk.qualifier].join('/'), row: chunks[0].rowKey, key: decode(chunks[0].rowKey),
  column: chunk.familyName + ':' + decode(chunk.qualifier), time: timeOf(chunk.timestampMicros), value: decode(chunk.value)})));

// ruleText writes a garbage collection rule as the cbt tool does.
export function ruleText(rule = {}) {
  const joined = (rules, word) => '(' + rules.map(ruleText).join(word) + ')';
  if (rule.maxNumVersions) return 'maxversions=' + rule.maxNumVersions;
  if (rule.maxAge) return 'maxage=' + rule.maxAge;
  if (rule.union) return joined(rule.union.rules, ' || ');
  return rule.intersection ? joined(rule.intersection.rules, ' && ') : '—';
}

export function bigtable(request, scope) {
  const project = 'projects/' + scope.project;
  async function call(path, signal, method = 'GET', body) {
    const response = await request(path, {method, signal, redirect: 'error',
      ...(body && {headers: {'Content-Type': 'application/json'}, body: JSON.stringify(body)})});
    return response.json();
  }
  async function all(name, kind, signal) {
    const found = [];
    for (let token = ''; token !== undefined;) {
      const page = await call(admin + name + '/' + kind + (token && '?pageToken=' + encodeURIComponent(token)), signal);
      found.push(...page[kind]);
      token = page.nextPageToken;
    }
    return found;
  }
  return {
    list: signal => all(project, 'instances', signal),
    async instance(name, signal) {
      return {instance: await call(admin + name, signal), clusters: await all(name, 'clusters', signal),
        profiles: await all(name, 'appProfiles', signal), tables: await all(name, 'tables', signal)};
    },
    async table(name, prefix, signal) {
      const table = await call(admin + name, signal);
      try {
        const replies = await call(data + name + ':readRows', signal, 'POST', {rowsLimit: String(pageRows), filter: {cellsPerColumnLimitFilter: 1},
          ...(prefix && {rows: {rowRanges: [prefixRange(prefix)]}})});
        return {table, cells: cellsOf(replies), more: replies.length === pageRows};
      } catch (cause) { // Large rows can be refused. The table can still be used.
        return {table, cells: [], refusal: cause.message};
      }
    },
    remove: (name, signal) => call(admin + name, signal, 'DELETE'),
    createInstance: ({id, displayName, clusterId, zone}, signal) => call(admin + project + '/instances', signal, 'POST',
      {instanceId: id, instance: {displayName}, clusters: {[clusterId]: {location: project + '/locations/' + zone, serveNodes: 1}}}),
    createTable: (instance, {tableId, family, versions}, signal) => call(admin + instance + '/tables', signal, 'POST',
      {tableId, table: {columnFamilies: {[family]: versions ? {gcRule: {maxNumVersions: Number(versions)}} : {}}}}),
    setCell: (table, {key, family, qualifier, value}, signal) => call(data + table + ':mutateRow', signal, 'POST',
      {rowKey: encode(key), mutations: [{setCell: {familyName: family, columnQualifier: encode(qualifier), timestampMicros: '-1', value: encode(value)}}]}),
    deleteRow: (table, row, signal) => call(data + table + ':mutateRow', signal, 'POST', {rowKey: row, mutations: [{deleteFromRow: {}}]}),
  };
}
