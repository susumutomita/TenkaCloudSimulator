// Pure helpers for the App Runner services panel. The simulator serves the
// AppRunner JSON 1.0 API; these helpers build its requests and validate what
// the panel sends or reads.
export const appRunnerOperations = ['CreateService', 'DescribeService', 'ListServices', 'PauseService', 'ResumeService', 'DeleteService', 'StartDeployment', 'ListOperations'];
const serviceArn = /^arn:aws:apprunner:[a-z0-9-]+:[0-9]{12}:service\/[A-Za-z0-9][A-Za-z0-9_-]{3,39}\/[0-9a-f]{32}$/;
const statuses = ['OPERATION_IN_PROGRESS', 'RUNNING', 'PAUSED', 'DELETED', 'CREATE_FAILED', 'DELETE_FAILED'];

export function appRunnerRequest(region, operation, input) {
  if (!appRunnerOperations.includes(operation)) throw Error('Unknown App Runner operation.');
  return {path: '/', options: {method: 'POST', redirect: 'error',
    headers: {'Content-Type': 'application/x-amz-json-1.0', 'X-Amz-Target': 'AppRunner.' + operation, 'X-Simulator-Region': region},
    body: JSON.stringify(input)}};
}

// A public ECR image names public.ecr.aws; anything else is a private ECR image.
export function appRunnerImageType(identifier) {
  return String(identifier).trim().startsWith('public.ecr.aws/') ? 'ECR_PUBLIC' : 'ECR';
}

// Only image sources exist: the simulator neither fetches Git nor builds code.
// Only the Python image runs, and it needs a start command.
export function appRunnerCreateInput({name, image, port, startCommand, accessRole}) {
  const identifier = String(image || '').trim(), type = appRunnerImageType(identifier);
  if (!String(name || '').trim()) throw Error('A service name is required.');
  if (!identifier) throw Error('An image identifier is required.');
  const repository = {ImageIdentifier: identifier, ImageRepositoryType: type}, configuration = {};
  if (String(port || '').trim()) {
    if (!/^[0-9]{1,5}$/.test(port.trim()) || Number(port) < 1 || Number(port) > 65535) throw Error('The port must be from 1 to 65535.');
    configuration.Port = port.trim();
  }
  if (String(startCommand || '').trim()) configuration.StartCommand = startCommand.trim();
  if (Object.keys(configuration).length) repository.ImageConfiguration = configuration;
  const source = {ImageRepository: repository};
  if (type === 'ECR') {
    if (!String(accessRole || '').trim()) throw Error('A private ECR image needs an access role ARN.');
    source.AuthenticationConfiguration = {AccessRoleArn: accessRole.trim()};
  }
  return {ServiceName: name.trim(), SourceConfiguration: source};
}

// The actions each status allows, as the official guide documents them: a paused
// service can only be resumed or deleted, one that failed to create can here only
// be deleted (UpdateService rebuilds it); a service in progress allows none.
export function appRunnerActions(status) {
  return {pause: status === 'RUNNING', resume: status === 'PAUSED', deploy: status === 'RUNNING', delete: ['RUNNING', 'PAUSED', 'CREATE_FAILED'].includes(status)};
}

// Timestamps arrive as epoch seconds.
export function appRunnerTime(value) {
  return typeof value === 'number' && Number.isFinite(value) ? new Date(Math.round(value * 1000)).toISOString() : '';
}

export function appRunnerRows(output) {
  if (!Array.isArray(output?.ServiceSummaryList)) throw Error('Invalid service list.');
  return output.ServiceSummaryList.map(row => {
    if (!serviceArn.test(row?.ServiceArn) || !statuses.includes(row.Status)) throw Error('Invalid service entry.');
    return {arn: row.ServiceArn, name: row.ServiceName || '', status: row.Status, url: row.ServiceUrl || '', created: appRunnerTime(row.CreatedAt)};
  });
}

export function appRunnerOperationRows(output) {
  if (!Array.isArray(output?.OperationSummaryList)) throw Error('Invalid operation list.');
  return output.OperationSummaryList.map(row => ({id: String(row?.Id || ''), type: String(row?.Type || ''), status: String(row?.Status || ''),
    started: appRunnerTime(row?.StartedAt), ended: appRunnerTime(row?.EndedAt)}));
}

// An empty body (for example a 204) is an empty answer, never a parse error.
export async function appRunnerCall(request, region, operation, input, signal) {
  const {path, options} = appRunnerRequest(region, operation, input);
  const response = await request(path, {...options, signal});
  const text = await response.text();
  const output = text ? JSON.parse(text) : {};
  if (!response.ok) throw Error(output.message || output.Message || output.__type || 'HTTP ' + response.status);
  return output;
}

// Follows NextToken to the end, up to maxPages; a repeated token is an error and
// a list still continuing at the limit is reported as truncated.
export async function appRunnerPages(request, region, operation, input, rows, signal, maxPages = 20) {
  const all = [], seen = new Set();
  let token;
  for (let page = 0; page < maxPages; page++) {
    const output = await appRunnerCall(request, region, operation, token ? {...input, NextToken: token} : input, signal);
    all.push(...rows(output));
    token = output.NextToken;
    if (!token) return {rows: all, truncated: false};
    if (seen.has(token)) throw Error('Repeated page token.');
    seen.add(token);
  }
  return {rows: all, truncated: true};
}
