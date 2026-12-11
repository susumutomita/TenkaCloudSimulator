// Pure helpers of the Amazon Forecast dataset import and dataset group panel.
export const TARGET = 'AmazonForecast.';
export const ROLE_ARN = /^arn:aws:iam::[0-9]{12}:role\/.+$/;
export const PATH = /^s3:\/\/[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]\/.*[^/]$/;
// Lists are followed to the end, bounded so a server that never stops paging
// cannot hang the panel.
export const MAX_PAGES = 50;

const text = value => String(value ?? '').trim();

// An empty body (for example an unexpected 204) is an empty object, never a crash.
export function parseBody(raw) {
  const value = String(raw ?? '').trim();
  return value ? JSON.parse(value) : {};
}

// The console's shared request function throws Error("<status>: <message>")
// for a refused call; such an error keeps its message.
export async function call(request, region, operation, input, signal) {
  const response = await request('/', {method: 'POST', signal, headers: {'Content-Type': 'application/x-amz-json-1.1',
    'X-Amz-Target': TARGET + operation, 'X-Simulator-Service': 'forecast', 'X-Simulator-Region': region}, body: JSON.stringify(input)});
  const body = parseBody(await response.text());
  if (!response.ok) throw Error(body.message || body.Message || 'HTTP ' + response.status);
  return body;
}

// listAll follows NextToken until the list ends: the first request carries no
// token and each returned token is sent with the next one.
export async function listAll(request, region, operation, member, signal) {
  const items = [];
  let token;
  for (let page = 0; page < MAX_PAGES; page++) {
    const body = await call(request, region, operation, token ? {NextToken: token} : {}, signal);
    items.push(...(body[member] || []));
    if (!body.NextToken) return items;
    token = body.NextToken;
  }
  throw Error('The list did not end after ' + MAX_PAGES + ' pages.');
}

// Returns {body} for CreateDatasetImportJob, or {error} naming the first problem.
export function importBody(form) {
  const name = text(form.name), dataset = text(form.dataset), path = text(form.path), role = text(form.role);
  if (!/^[a-zA-Z][a-zA-Z0-9_]{0,62}$/.test(name)) return {error: 'Enter a job name that starts with a letter and holds letters, digits and underscores.'};
  if (!dataset) return {error: 'Choose a dataset.'};
  if (!PATH.test(path)) return {error: 'Enter the path of one object, s3://bucket/key.'};
  if (!ROLE_ARN.test(role)) return {error: 'Enter the ARN of an IAM role that trusts forecast.amazonaws.com.'};
  const body = {DatasetImportJobName: name, DatasetArn: dataset, DataSource: {S3Config: {Path: path, RoleArn: role}},
    ImportMode: form.mode === 'INCREMENTAL' ? 'INCREMENTAL' : 'FULL'};
  if (form.timestampFormat) body.TimestampFormat = form.timestampFormat;
  return {body};
}

// Rows of FieldStatistics, sorted by field name.
export function statisticRows(statistics) {
  return Object.keys(statistics || {}).sort().map(field => {
    const s = statistics[field] || {};
    return {key: field, field, count: s.Count ?? '', distinct: s.CountDistinct ?? '', nulls: s.CountNull ?? '', nans: s.CountNan ?? '',
      min: s.Min ?? '', max: s.Max ?? '', avg: s.Avg ?? '', stddev: s.Stddev ?? ''};
  });
}

// Section state for one selected resource. Every selection starts empty, so
// nothing of the previous resource can be shown or written.
export function select(arn) {
  return {arn: arn || '', status: arn ? 'loading' : 'none', detail: null, error: null};
}

// loaded applies a Describe answer for arn; an answer for a resource that is
// no longer selected is dropped.
export function loaded(state, arn, detail, error) {
  if (state.arn !== arn) return state;
  return error ? {...state, status: 'error', detail: null, error} : {...state, status: 'loaded', detail, error: null};
}

// A group update uses only datasets chosen for the group whose own Describe answered.
export function groupBody(state, chosen) {
  if (state.status !== 'loaded' || !state.arn) return null;
  return {DatasetGroupArn: state.arn, DatasetArns: [...chosen]};
}
