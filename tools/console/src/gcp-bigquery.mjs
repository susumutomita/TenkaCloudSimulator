const endpoint = '/_simulator/providers/gcp/bigquery/v2';
const projectID = /^[a-z][a-z0-9-]{4,28}[a-z0-9]$/;
const microseconds = '&formatOptions.useInt64Timestamp=true';

// Discovery is presentation only. The service checks its owner on every request.
export function bigQueryScope(value) {
  return value?.console === true && value.endpoint === endpoint && value.reference === '/_simulator/docs/gcp-bigquery.html'
    && typeof value.project === 'string' && projectID.test(value.project) ? value : null;
}

// cellText shows one value of a column. A TIMESTAMP is a count of microseconds; NULL stays null.
export function cellText(type, value) {
  if (value === null || type !== 'TIMESTAMP') return value;
  const micros = BigInt(value), fraction = ((micros % 1000000n) + 1000000n) % 1000000n;
  const seconds = new Date(Number((micros - fraction) / 1000n)).toISOString().slice(0, 19).replace('T', ' ');
  return seconds + (fraction ? '.' + String(fraction).padStart(6, '0') : '') + ' UTC';
}

// gridRows turns the rows of a reply into one array of texts for each row.
export function gridRows(schema, rows = []) {
  return rows.map(({f}) => f.map((cell, column) => cellText(schema.fields[column].type, cell.v)));
}

export const previewQuery = (dataset, table) => 'SELECT *\nFROM `' + dataset + '.' + table + '`\nLIMIT 100';

export function bigQuery(request, scope) {
  const project = endpoint + '/projects/' + scope.project;
  async function call(path, signal, body) {
    const response = await request(project + path, {method: body ? 'POST' : 'GET', signal, redirect: 'error',
      ...(body && {headers: {'Content-Type': 'application/json'}, body: JSON.stringify(body)})});
    return response.json();
  }
  async function every(path, member, signal) {
    const found = [];
    let token = '';
    do {
      const page = await call(path + '?maxResults=100' + (token && '&pageToken=' + encodeURIComponent(token)), signal);
      found.push(...(page[member] || []));
      token = page.nextPageToken || '';
    } while (token);
    return found;
  }
  return {
    datasets: async signal => (await every('/datasets', 'datasets', signal)).map(item => item.datasetReference.datasetId),
    tables: async (dataset, signal) => (await every('/datasets/' + dataset + '/tables', 'tables', signal)).map(item => item.tableReference.tableId),
    async table(dataset, id, signal) {
      const path = '/datasets/' + dataset + '/tables/' + encodeURIComponent(id);
      const table = await call(path, signal);
      const page = await call(path + '/data?maxResults=100' + microseconds, signal);
      return {id, dataset, schema: table.schema, total: table.numRows, rows: gridRows(table.schema, page.rows)};
    },
    async query(query, signal) {
      const reply = await call('/queries', signal, {query, useLegacySql: false, maxResults: 100, formatOptions: {useInt64Timestamp: true}});
      return {schema: reply.schema, total: reply.totalRows, bytes: reply.totalBytesProcessed, rows: gridRows(reply.schema, reply.rows)};
    },
  };
}
