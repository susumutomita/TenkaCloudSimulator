// Native AWS Data Exchange calls for the assets and S3 jobs of one revision.
// Every value shown comes from a response of the simulator's own REST API.
export const dataExchangeOperations = ['CreateJob', 'StartJob', 'CancelJob', 'ListJobs', 'ListRevisionAssets', 'UpdateAsset', 'DeleteAsset'];

const identifier = /^[a-zA-Z0-9]{30,40}$/;
const states = ['WAITING', 'IN_PROGRESS', 'ERROR', 'COMPLETED', 'CANCELLED', 'TIMED_OUT'];
const kinds = ['IMPORT_ASSETS_FROM_S3', 'EXPORT_ASSETS_TO_S3'];
// Most local lists are one page; a longer chain of tokens is a broken server.
const maxPages = 20;
const isId = value => typeof value === 'string' && identifier.test(value);

export function dataExchangeAvailable(service) {
  return service?.model === 'dataexchange' && dataExchangeOperations.every(operation => service.operations?.includes(operation));
}

// A 202 or 204 answer has no body; any other answer must be a JSON object.
export async function dataExchangeCall(request, region, method, path, query, body, signal) {
  const search = new URLSearchParams(query || {}).toString();
  const response = await request(path + (search ? '?' + search : ''), {method, signal, redirect: 'error',
    headers: {'X-Simulator-Service': 'dataexchange', 'X-Simulator-Region': region, ...(body ? {'Content-Type': 'application/json'} : {})},
    ...(body ? {body: JSON.stringify(body)} : {})});
  const text = await response.text();
  let parsed = {};
  if (text) { try { parsed = JSON.parse(text); } catch { parsed = null; } }
  if (response.ok === false) throw Error(parsed && (parsed.message || parsed.Message) || 'Data Exchange returned HTTP ' + response.status + '.');
  if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) throw Error('Invalid Data Exchange response.');
  return parsed;
}

async function pages(request, region, path, query, member, row, signal) {
  const rows = [], tokens = new Set();
  let token = '';
  for (let page = 0; ; page++) {
    if (page === maxPages) throw Error('Data Exchange returned more pages than the simulator can hold.');
    const output = await dataExchangeCall(request, region, 'GET', path, token ? {...query, nextToken: token} : query, null, signal);
    if (!Array.isArray(output[member])) throw Error('Invalid Data Exchange list.');
    for (const item of output[member]) rows.push(row(item));
    token = output.NextToken;
    if (token === undefined || token === null) return rows;
    if (typeof token !== 'string' || !token || tokens.has(token) || !output[member].length) throw Error('Invalid Data Exchange page token.');
    tokens.add(token);
  }
}

export function dataSetRow(item) {
  if (!item || !isId(item.Id) || typeof item.Name !== 'string' || item.AssetType === undefined) throw Error('Invalid Data Exchange data set.');
  return {id: item.Id, name: item.Name, assetType: item.AssetType};
}

export function revisionRow(item) {
  if (!item || !isId(item.Id) || typeof item.Finalized !== 'boolean') throw Error('Invalid Data Exchange revision.');
  return {id: item.Id, finalized: item.Finalized, comment: item.Comment || ''};
}

export function assetRow(item) {
  const size = item?.AssetDetails?.S3SnapshotAsset?.Size;
  if (!item || !isId(item.Id) || typeof item.Name !== 'string' || typeof size !== 'number') throw Error('Invalid Data Exchange asset.');
  return {id: item.Id, name: item.Name, size};
}

export function jobRow(item) {
  if (!item || !isId(item.Id) || !states.includes(item.State) || !kinds.includes(item.Type)) throw Error('Invalid Data Exchange job.');
  const errors = Array.isArray(item.Errors) ? item.Errors.map(e => String(e.Code) + ': ' + String(e.Message)) : [];
  return {id: item.Id, state: item.State, type: item.Type, errors, createdAt: String(item.CreatedAt || '')};
}

export const listDataSets = (request, region, signal) => pages(request, region, '/v1/data-sets', {}, 'DataSets', dataSetRow, signal);
export const listRevisions = (request, region, dataSet, signal) => pages(request, region, '/v1/data-sets/' + dataSet + '/revisions', {}, 'Revisions', revisionRow, signal);
export const listAssets = (request, region, ids, signal) => pages(request, region, '/v1/data-sets/' + ids.dataSet + '/revisions/' + ids.revision + '/assets', {}, 'Assets', assetRow, signal);
export const listJobs = (request, region, ids, signal) => pages(request, region, '/v1/jobs', {dataSetId: ids.dataSet, revisionId: ids.revision}, 'Jobs', jobRow, signal);

// The request bodies of the two job types, shaped exactly as the SDK sends them.
export function importJob(ids, bucket, key) {
  return {Type: 'IMPORT_ASSETS_FROM_S3', Details: {ImportAssetsFromS3: {DataSetId: ids.dataSet, RevisionId: ids.revision, AssetSources: [{Bucket: bucket, Key: key}]}}};
}

export function exportJob(ids, assetId, bucket, key) {
  return {Type: 'EXPORT_ASSETS_TO_S3', Details: {ExportAssetsToS3: {DataSetId: ids.dataSet, RevisionId: ids.revision,
    AssetDestinations: [{AssetId: assetId, Bucket: bucket, ...(key ? {Key: key} : {})}]}}};
}

export async function runJob(request, region, body, signal) {
  const job = await dataExchangeCall(request, region, 'POST', '/v1/jobs', null, body, signal);
  if (!isId(job.Id)) throw Error('Invalid Data Exchange job.');
  await dataExchangeCall(request, region, 'PATCH', '/v1/jobs/' + job.Id, null, null, signal);
  const done = await dataExchangeCall(request, region, 'GET', '/v1/jobs/' + job.Id, null, null, signal);
  return jobRow(done);
}
