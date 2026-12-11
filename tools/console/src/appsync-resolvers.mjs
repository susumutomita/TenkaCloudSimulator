// Native AWS AppSync calls for the schema and the resolvers of one GraphQL
// API. Every value the panel shows comes from a response of the simulator's
// own REST API and is checked against the API and type it was asked for.
export const appSyncOperations = ['GetSchemaCreationStatus', 'GetIntrospectionSchema', 'ListResolvers', 'DeleteResolver'];

const apiId = /^[a-z0-9]{26}$/;
const graphqlName = /^[_A-Za-z][_0-9A-Za-z]*$/;
const statuses = ['NOT_APPLICABLE', 'SUCCESS', 'FAILED'];
// An API stores at most 200 resolvers and a page holds 25, so a type has at most 8 pages.
const maxPages = 8;

export function validTypeName(name) {
  return typeof name === 'string' && name.length <= 65536 && graphqlName.test(name);
}

// The GraphQL API of a GetGraphqlApi detail row, or null when the row is not
// a GraphQL API of the selected Region that this panel can address.
export function appSyncAPI(service, resource, detail, region) {
  if (service?.model !== 'appsync' || resource?.kind !== 'graphqlApi' ||
      !appSyncOperations.every(operation => service.operations?.includes(operation))) return null;
  const id = detail?.apiId, arn = detail?.arn;
  if (typeof id !== 'string' || !apiId.test(id) || typeof arn !== 'string') return null;
  const parts = arn.split(':');
  if (parts.length !== 6 || parts[0] !== 'arn' || parts[2] !== 'appsync' || parts[3] !== region ||
      !/^[0-9]{12}$/.test(parts[4]) || parts[5] !== 'apis/' + id) return null;
  return {id, arn};
}

async function send(request, region, method, path, signal) {
  return request('/v1/apis/' + path, {method, signal, redirect: 'error',
    headers: {'X-Simulator-Service': 'appsync', 'X-Simulator-Region': region}});
}

function apiPath(api, suffix) {
  if (!apiId.test(api.id)) throw Error('Invalid GraphQL API ID.');
  return api.id + suffix;
}

// Reads the status of the last schema creation and the accepted definition.
// definition is null when the API has no accepted schema.
export async function readSchema(request, region, api, signal) {
  const output = await (await send(request, region, 'GET', apiPath(api, '/schemacreation'), signal)).json();
  if (!statuses.includes(output?.status) || output.details !== undefined && typeof output.details !== 'string')
    throw Error('Invalid AWS AppSync schema status.');
  const schema = {status: output.status, details: output.details ?? '', definition: null};
  if (schema.status === 'NOT_APPLICABLE') return schema;
  try {
    schema.definition = await (await send(request, region, 'GET', apiPath(api, '/schema?format=SDL'), signal)).text();
  } catch (failure) {
    // Only a first attempt that failed leaves an API without a definition.
    if (failure?.code !== 'NotFoundException' || schema.status !== 'FAILED') throw failure;
  }
  return schema;
}

export function resolverRow(item, api, typeName) {
  if (!item || typeof item !== 'object' || item.typeName !== typeName || !validTypeName(item.fieldName) ||
      item.resolverArn !== api.arn + '/types/' + typeName + '/resolvers/' + item.fieldName ||
      item.kind !== 'UNIT' || !validTypeName(item.dataSourceName) ||
      item.code !== undefined && typeof item.code !== 'string')
    throw Error('Invalid AWS AppSync resolver.');
  return {typeName, fieldName: item.fieldName, dataSource: item.dataSourceName, arn: item.resolverArn,
    // A resolver holds APPSYNC_JS code or VTL mapping templates; the simulator runs neither.
    language: item.code === undefined ? 'VTL' : 'APPSYNC_JS'};
}

// Lists every resolver of one type, following each nextToken once.
export async function listResolvers(request, region, api, typeName, signal) {
  if (!validTypeName(typeName)) throw Error('A type name starts with a letter or underscore and holds letters, digits and underscores.');
  const rows = [], fields = new Set(), tokens = new Set();
  let token = '';
  for (let page = 0; ; page++) {
    if (page === maxPages) throw Error('AWS AppSync returned more resolver pages than an API can hold.');
    const path = apiPath(api, '/types/' + typeName + '/resolvers' + (token ? '?nextToken=' + encodeURIComponent(token) : ''));
    const output = await (await send(request, region, 'GET', path, signal)).json();
    if (!Array.isArray(output?.resolvers)) throw Error('Invalid AWS AppSync resolver list.');
    for (const item of output.resolvers) {
      const row = resolverRow(item, api, typeName);
      if (fields.has(row.fieldName)) throw Error('AWS AppSync listed a resolver twice.');
      fields.add(row.fieldName);
      rows.push(row);
    }
    token = output.nextToken;
    if (token === undefined || token === null) return rows;
    if (typeof token !== 'string' || !token || tokens.has(token) || !output.resolvers.length)
      throw Error('Invalid AWS AppSync resolver list token.');
    tokens.add(token);
  }
}

// Deletes the resolver of a listed row. The type and field come from the row
// that was listed, never from an input the user may have changed since.
export async function deleteResolver(request, region, api, row, signal) {
  if (!validTypeName(row?.typeName) || !validTypeName(row.fieldName) ||
      row.arn !== api.arn + '/types/' + row.typeName + '/resolvers/' + row.fieldName) throw Error('Invalid AWS AppSync resolver.');
  // DeleteResolver answers 200; its body is empty or an empty object and is not read.
  const response = await send(request, region, 'DELETE', apiPath(api, '/types/' + row.typeName + '/resolvers/' + row.fieldName), signal);
  if (response.status !== 200) throw Error('AWS AppSync did not confirm the deletion.');
}

// sequence() serializes the loads of one section. Starting a load aborts the
// one before it, and only the outcome of the latest load reaches apply, so a
// response for an earlier selection can never be shown under the current one.
export function sequence() {
  let controller = null;
  return {
    async run(task, apply) {
      controller?.abort();
      const mine = controller = new AbortController();
      let outcome;
      try { outcome = {value: await task(mine.signal)}; } catch (error) { outcome = {error}; }
      if (controller === mine) apply(outcome);
    },
    stop() { controller?.abort(); controller = null; },
  };
}
