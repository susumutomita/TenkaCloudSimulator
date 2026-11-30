// The AWS console has one LiveAnalytics product, with database/table and
// query workflows: https://docs.aws.amazon.com/timestream/latest/developerguide/console_timestream.html
// The simulator keeps its two native SDK/Scalar models. This file only decides
// whether a local, table-scoped navigation link can be shown or followed.
export const TIMESTREAM_CATALOG_PRODUCT = Object.freeze({
  model: 'timestream-write', title: 'Amazon Timestream for LiveAnalytics', category: 'database',
});

const write = {model: TIMESTREAM_CATALOG_PRODUCT.model, title: TIMESTREAM_CATALOG_PRODUCT.title,
  serviceId: 'Timestream Write', operations: ['ListDatabases', 'ListTables', 'DescribeTable', 'WriteRecords']};
const query = {model: 'timestream-query', title: TIMESTREAM_CATALOG_PRODUCT.title + ' Query',
  serviceId: 'Timestream Query', operations: ['DescribeEndpoints', 'Query']};
const aliases = new Set([
  'timestream', 'amazon timestream', 'aws timestream', 'liveanalytics', 'timestream for liveanalytics',
  'amazon timestream for liveanalytics', 'aws timestream for liveanalytics', 'timestream write', 'timestream-write',
  'timestream query', 'timestream-query', 'timestream for liveanalytics query',
  'amazon timestream for liveanalytics query',
]);
const localRegions = new Set(['us-east-1', 'us-west-2', 'ap-northeast-1', 'eu-west-1']);
const accountId = /^[0-9]{12}$/;
const descriptorPath = '/_simulator/v1/catalog/aws';
const namedWrite = {...write, operations: ['ListDatabases']};
const namedSpec = model => model === write.model ? namedWrite : model === query.model ? query : undefined;

function only(entries, key, value) {
  if (!Array.isArray(entries)) return undefined;
  const matches = entries.filter(entry => entry?.[key] === value);
  return matches.length === 1 ? matches[0] : undefined;
}

function summary(entries, spec) {
  const entry = only(entries, 'model', spec.model);
  return entry?.title === spec.title && entry.serviceId === spec.serviceId && entry.protocol === 'json' &&
    Number.isInteger(entry.operations) && entry.operations >= spec.operations.length ? entry : undefined;
}

function localCatalog(capabilities, region) {
  const catalog = capabilities?.services?.catalog;
  return capabilities?.consoleScope == null && localRegions.has(region) && Array.isArray(capabilities?.regions) &&
    capabilities.regions.includes(region) && catalog?.descriptors === descriptorPath ? catalog : null;
}

function advertised(capabilities, region) {
  const catalog = localCatalog(capabilities, region);
  if (!catalog) return null;
  const writeSummary = summary(catalog.services, write);
  const querySummary = summary(catalog.services, query);
  return writeSummary && querySummary ? {writeSummary, querySummary} : null;
}

// Closed whole-name aliases; an unrelated product or mere substring does not
// get relabelled. All aliases select the same product, not a SQL-editor card.
export function timestreamCatalogProduct({capabilities, region, query: search = ''} = {}) {
  if (typeof search !== 'string') return null;
  const exact = search.normalize('NFKC').trim().toLowerCase();
  return (!exact || aliases.has(exact)) && advertised(capabilities, region) ? TIMESTREAM_CATALOG_PRODUCT : null;
}

export const TIMESTREAM_PRODUCT_ID = 'timestream-liveanalytics';
export function timestreamCatalogLandingHref(capabilities, region) {
  return timestreamCatalogProduct({capabilities, region})
    ? '#/catalog?' + new URLSearchParams({region, service: TIMESTREAM_CATALOG_PRODUCT.model})
    : null;
}

function nativeModel(descriptors, spec, entry) {
  const descriptor = only(descriptors, 'model', spec.model);
  const operations = descriptor?.operations;
  if (descriptor?.title !== entry.title || descriptor.serviceId !== entry.serviceId || descriptor.protocol !== entry.protocol ||
      descriptor.apiVersion !== '2018-11-01' || descriptor.jsonVersion !== '1.0' || descriptor.targetPrefix !== 'Timestream_20181101' ||
      descriptor.iamPrefix !== 'timestream' || descriptor.signingName !== 'timestream' ||
      descriptor.global !== undefined && descriptor.global !== false || typeof descriptor.account !== 'string' ||
      descriptor.account.length !== 12 || !accountId.test(descriptor.account) ||
      !Array.isArray(operations) || operations.length !== entry.operations || new Set(operations).size !== operations.length ||
      operations.some(name => typeof name !== 'string' || !name) || !spec.operations.every(name => operations.includes(name))) return null;
  return descriptor;
}

function wire(operation, name, parent) {
  return operation?.name === name && operation.method === 'POST' && operation.uri === '/' && operation.parent === parent &&
    operation.fixed === undefined;
}

function bodyMember(operation, name, type) {
  const member = only(operation.members, 'name', name);
  return member?.type === type && member.location === undefined && member.locationName === undefined ? member : undefined;
}

function listEdge(resource, operationName, responseKey, nameWire, parent) {
  const operation = resource?.operations?.list;
  if (resource?.nameWire !== nameWire || resource.arnWire !== 'Arn' || !wire(operation, operationName, parent) ||
      operation.items !== responseKey || operation.itemName !== nameWire || operation.itemArn !== 'Arn' ||
      operation.inputToken !== 'NextToken' || operation.outputToken !== 'NextToken' ||
      !Array.isArray(operation.members) || operation.members.length !== (parent ? 3 : 2)) return false;
  const max = bodyMember(operation, 'MaxResults', 'integer');
  const token = bodyMember(operation, 'NextToken', 'string');
  return max?.min === 1 && max.max === 20 && !max.required && !!token && !token.required &&
    // In the official shape DatabaseName is optional, but the native local
    // ListTables requires it and dispatches through this exact parent edge.
    (!parent || !!bodyMember(operation, parent, 'string'));
}

function databaseList(descriptor) {
  const database = only(descriptor.resources, 'kind', 'database');
  return database && descriptor.resources[0] === database && database.parent === undefined &&
    listEdge(database, 'ListDatabases', 'Databases', 'DatabaseName');
}

function noQueryResources(descriptor) {
  return descriptor.resources === null || Array.isArray(descriptor.resources) && descriptor.resources.length === 0;
}

export function timestreamCatalogTableAvailable({capabilities, descriptors, region} = {}) {
  const scope = advertised(capabilities, region);
  if (!scope) return false;
  const writeModel = nativeModel(descriptors, write, scope.writeSummary);
  const queryModel = nativeModel(descriptors, query, scope.querySummary);
  if (!writeModel || !queryModel || writeModel.account !== queryModel.account || !noQueryResources(queryModel)) return false;
  const table = only(writeModel.resources, 'kind', 'table');
  const describe = table?.operations?.read;
  return !!databaseList(writeModel) && table?.parent === 'database' &&
    listEdge(table, 'ListTables', 'Tables', 'TableName', 'DatabaseName') &&
    wire(describe, 'DescribeTable', 'DatabaseName') && describe.wrapper === 'Table' && describe.lookup === 'TableName' &&
    describe.lookupKey === 'name' && Array.isArray(describe.members) && describe.members.length === 2 &&
    ['DatabaseName', 'TableName'].every(name => bodyMember(describe, name, 'string')?.required === true);
}

// Before any descriptor/native request, distinguish ordinary catalog use,
// malformed coordinates, and named bookmarks unsupported by the current
// regional session. The existing generic catalog route is not redefined.
export function timestreamCatalogAdmission({capabilities, region, model, resource} = {}) {
  if (model === undefined && resource === undefined) return 'generic';
  const spec = namedSpec(model);
  if (!spec || resource !== undefined && (resource !== 'table' || model !== write.model)) return 'invalid';
  const catalog = localCatalog(capabilities, region);
  if (!catalog || !summary(catalog.services, spec) || resource === 'table' && !advertised(capabilities, region)) return 'unavailable';
  return 'named';
}

// Only a current server descriptor can bind a named request. Plain Write or
// Query bookmarks need their own model; the table subview explicitly bridges
// both, and never silently falls back to a different resource kind.
export function timestreamCatalogInitialSelection({capabilities, region, model, resource, descriptors} = {}) {
  if (timestreamCatalogAdmission({capabilities, region, model, resource}) !== 'named') return null;
  if (resource === 'table') return timestreamCatalogTableAvailable({capabilities, descriptors, region}) ? {model, kind: resource} : null;
  const spec = namedSpec(model);
  const descriptor = nativeModel(descriptors, spec, summary(localCatalog(capabilities, region).services, spec));
  if (!descriptor || !(model === write.model ? databaseList(descriptor) : noQueryResources(descriptor))) return null;
  return {model, kind: ''};
}

export function timestreamCatalogTableHref({capabilities, descriptors, region, writing = false} = {}) {
  if (writing || !timestreamCatalogTableAvailable({capabilities, descriptors, region})) return null;
  return '#/catalog?' + new URLSearchParams({region, resource: 'table', service: write.model});
}

function timestreamBookmark(hash) {
  if (typeof hash !== 'string') return undefined;
  const separator = hash.indexOf('?');
  if (separator === -1) return undefined;
  const params = new URLSearchParams(hash.slice(separator + 1));
  const models = params.getAll('service'), regions = params.getAll('region');
  const resource = params.getAll('resource');
  // Recognizable malformed spellings are Timestream intent, not permission
  // to fall through to a generic catalog. Leave unrelated models alone.
  const tableIntent = resource.some(value => value.trim().toLowerCase() === 'table');
  const modelIntent = models.some(model => /^timestream-(?:write|query)/i.test(model.trim()));
  if (!tableIntent && !modelIntent) return undefined;
  if (hash.slice(0, separator) !== '#/catalog' || models.length !== 1 || !namedSpec(models[0]) ||
      regions.length > 1 || regions.length === 1 && !localRegions.has(regions[0]) ||
      params.size !== models.length + regions.length + resource.length) return null;
  if (resource.length && (models[0] !== write.model || regions.length !== 1 || resource.length !== 1 || resource[0] !== 'table')) return null;
  return {model: models[0], region: regions[0] ?? 'us-east-1', resource: resource[0]};
}

export function timestreamCatalogModelFromHash(hash) {
  return timestreamBookmark(hash)?.model;
}

// Undefined preserves the plain catalog links. Null denotes a malformed
// Timestream bookmark, never a request for an implicit/default resource.
export function timestreamCatalogTableFromHash(hash) {
  const bookmark = timestreamBookmark(hash);
  return bookmark === null ? null : bookmark?.resource;
}

export function timestreamCatalogRegionFromHash(hash) {
  return timestreamBookmark(hash)?.region ?? null;
}
