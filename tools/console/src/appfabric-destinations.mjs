// Native AppFabric calls for the ingestion destinations of one ingestion. Every
// value shown comes from a response of the simulator's own REST API and is
// checked against the ingestion it was asked for before it is displayed.
export const appFabricDestinationOperations = ['ListIngestionDestinations'];

const uuid = /^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$/;
const schemas = ['ocsf', 'raw'];
const formats = ['json', 'parquet'];
const statuses = ['Active', 'Failed'];
// An ingestion holds at most 5 destinations, so a few pages are plenty.
const maxPages = 20;

// The ingestion of a GetIngestion detail row, or null when the row is not an
// ingestion of the selected Region that this panel can address.
export function appFabricIngestion(service, resource, detail, region) {
  if (service?.model !== 'appfabric' || resource?.kind !== 'ingestion' ||
      !appFabricDestinationOperations.every(operation => service.operations?.includes(operation))) return null;
  const arn = detail?.arn;
  if (typeof arn !== 'string') return null;
  const parts = arn.split(':');
  if (parts.length !== 6 || parts[0] !== 'arn' || parts[2] !== 'appfabric' || parts[3] !== region || !/^[0-9]{12}$/.test(parts[4])) return null;
  const path = parts[5].split('/');
  if (path.length !== 4 || path[0] !== 'appbundle' || path[2] !== 'ingestion' || !uuid.test(path[1]) || !uuid.test(path[3])) return null;
  return {arn, bundle: path[1], id: path[3]};
}

async function get(request, region, path, query, signal) {
  const suffix = Object.keys(query).length ? '?' + new URLSearchParams(query).toString() : '';
  const response = await request(path + suffix, {method: 'GET', signal, redirect: 'error', headers: {'X-Simulator-Service': 'appfabric', 'X-Simulator-Region': region}});
  let body;
  try { body = await response.json(); } catch { body = null; }
  // An API error is shown as the service reported it, not as a malformed list.
  if (response.ok === false) throw Error(typeof body?.message === 'string' && body.message ? body.message : 'AppFabric returned HTTP ' + response.status + '.');
  return body;
}

// One destination of a ListIngestionDestinations page: the page holds the ARN
// only, so the row is completed from GetIngestionDestination.
export function destinationRow(item, ingestion) {
  const destination = item?.ingestionDestination ?? item;
  const arn = destination?.arn;
  const prefix = ingestion.arn + '/ingestiondestination/';
  if (typeof arn !== 'string' || !arn.startsWith(prefix) || !uuid.test(arn.slice(prefix.length))) throw Error('Invalid AppFabric ingestion destination.');
  const audit = destination.destinationConfiguration?.auditLog?.destination;
  const processing = destination.processingConfiguration?.auditLog;
  if (destination.ingestionArn !== undefined && destination.ingestionArn !== ingestion.arn) throw Error('Invalid AppFabric ingestion destination.');
  let target = '', name = '';
  if (audit?.s3Bucket && typeof audit.s3Bucket.bucketName === 'string') {
    target = 'Amazon S3'; name = audit.s3Bucket.bucketName + (typeof audit.s3Bucket.prefix === 'string' ? '/' + audit.s3Bucket.prefix : '');
  } else if (audit?.firehoseStream && typeof audit.firehoseStream.streamName === 'string') {
    target = 'Amazon Data Firehose'; name = audit.firehoseStream.streamName;
  } else if (destination.destinationConfiguration !== undefined) throw Error('Invalid AppFabric ingestion destination.');
  const schema = schemas.includes(processing?.schema) ? processing.schema : '';
  const format = formats.includes(processing?.format) ? processing.format : '';
  const status = statuses.includes(destination.status) ? destination.status : '';
  const reason = status === 'Failed' && typeof destination.statusReason === 'string' ? destination.statusReason : '';
  return {arn, id: arn.slice(prefix.length), target, name, schema, format, status, reason};
}

// Reads every page of the destinations, then each destination, following each
// token once.
export async function listDestinations(request, region, ingestion, signal) {
  const base = '/appbundles/' + encodeURIComponent(ingestion.bundle) + '/ingestions/' + encodeURIComponent(ingestion.id) + '/ingestiondestinations';
  const summaries = [], tokens = new Set();
  let token = '';
  for (let page = 0; ; page++) {
    if (page === maxPages) throw Error('AppFabric returned more pages than an ingestion can hold.');
    const output = await get(request, region, base, token ? {nextToken: token} : {}, signal);
    if (!Array.isArray(output?.ingestionDestinations)) throw Error('Invalid AppFabric destination list.');
    for (const item of output.ingestionDestinations) {
      if (typeof item?.arn !== 'string') throw Error('Invalid AppFabric ingestion destination.');
      summaries.push(item.arn);
    }
    token = output.nextToken;
    if (token === undefined || token === null) break;
    if (typeof token !== 'string' || !token || tokens.has(token) || !output.ingestionDestinations.length) throw Error('Invalid AppFabric page token.');
    tokens.add(token);
  }
  const rows = [];
  for (const arn of summaries) {
    const id = arn.slice(arn.lastIndexOf('/') + 1);
    const output = await get(request, region, base + '/' + encodeURIComponent(id), {}, signal);
    rows.push(destinationRow(output?.ingestionDestination, ingestion));
  }
  return rows;
}
