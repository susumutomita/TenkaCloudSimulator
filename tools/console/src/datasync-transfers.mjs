// Pure helpers for the AWS DataSync S3 transfer panel.
export const TARGET = 'FmrsService.';
export const ROLE_ARN = /^arn:aws:iam::[0-9]{12}:role\/.+$/;
export const BUCKET = /^[a-zA-Z0-9.\-_]{1,255}$/;
export const STORAGE_CLASSES = ['STANDARD', 'INTELLIGENT_TIERING'];
// ListLocations and ListTasks are followed to the end, bounded so a server
// that never stops paging cannot hang the panel.
export const MAX_PAGES = 50;

const text = value => String(value ?? '').trim();

// Returns {body} for CreateLocationS3, or {error} naming the first problem.
export function locationBody(form) {
  const bucket = text(form.bucket), role = text(form.role), subdirectory = text(form.subdirectory);
  const storageClass = form.storageClass || 'STANDARD';
  if (!BUCKET.test(bucket)) return {error: 'Enter the name of a local S3 bucket.'};
  if (!ROLE_ARN.test(role)) return {error: 'Enter the ARN of an IAM role that trusts datasync.amazonaws.com.'};
  if (!STORAGE_CLASSES.includes(storageClass)) return {error: 'The local S3 store keeps STANDARD and INTELLIGENT_TIERING objects only.'};
  const body = {S3BucketArn: 'arn:aws:s3:::' + bucket, S3StorageClass: storageClass, S3Config: {BucketAccessRoleArn: role}};
  if (subdirectory) body.Subdirectory = subdirectory;
  return {body};
}

// Returns {body} for CreateTask, or {error}.
export function taskBody(form) {
  const source = text(form.source), destination = text(form.destination), name = text(form.name), excludes = text(form.excludes);
  if (!source || !destination) return {error: 'Choose a source and a destination location.'};
  const body = {SourceLocationArn: source, DestinationLocationArn: destination};
  if (name) body.Name = name;
  if (excludes) body.Excludes = [{FilterType: 'SIMPLE_PATTERN', Value: excludes}];
  return {body};
}

// An empty body (for example an unexpected 204) is an empty object, never a crash.
export function parseBody(raw) {
  const value = String(raw ?? '').trim();
  return value ? JSON.parse(value) : {};
}

export async function call(request, region, operation, input, signal) {
  const response = await request('/', {method: 'POST', signal, headers: {'Content-Type': 'application/x-amz-json-1.1',
    'X-Amz-Target': TARGET + operation, 'X-Simulator-Service': 'datasync', 'X-Simulator-Region': region}, body: JSON.stringify(input)});
  const body = parseBody(await response.text());
  if (!response.ok) throw Error(body.message || body.Message || 'HTTP ' + response.status);
  return body;
}

// listAll follows NextToken until the list ends and returns every item.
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

// Execution pages: tokens[0] is always undefined (the first page has no
// token); a returned NextToken is stored at the next page's index.
export function executionInput(task, tokens, index, pageSize) {
  const input = {TaskArn: task, MaxResults: pageSize};
  if (tokens[index]) input.NextToken = tokens[index];
  return input;
}

export function storeToken(tokens, index, next) {
  const out = tokens.slice(0, index + 1);
  if (next) out[index + 1] = next;
  return out;
}

// The open task and its execution pages. epoch grows on every task change,
// so a response requested for another task (or before a change) is dropped.
export const EXECUTION_PAGE = 10;
export const emptyView = Object.freeze({task: '', rows: [], tokens: [undefined], page: 0, epoch: 0});

// Opening, creating or deleting a task drops the previous task's rows and
// page tokens at once; nothing of it can be shown or sent with the new task.
export function switchTask(view, task) {
  return {task, rows: [], tokens: [undefined], page: 0, epoch: view.epoch + 1};
}

// Opens a task, or none with ''. The switched view is published before the
// task's first page is requested for it, so the previous task's rows are not
// shown and its page tokens are not sent while that page loads.
export function openTask(current, task, publish, load) {
  const next = switchTask(current, task);
  publish(next);
  return task ? load(next, 0) : Promise.resolve();
}

// The request for one page of the view's task, bound to the view's epoch.
export function pageRequest(view, index) {
  return {task: view.task, epoch: view.epoch, index, input: executionInput(view.task, view.tokens, index, EXECUTION_PAGE)};
}

// Applies a page response only to the view it was requested for.
export function acceptPage(view, request, nextToken, rows) {
  if (view.epoch !== request.epoch || view.task !== request.task) return view;
  return {...view, rows, page: request.index, tokens: storeToken(view.tokens, request.index, nextToken)};
}

// Seconds since the epoch (JSON 1.1 timestamps) to an ISO string.
export function when(seconds) {
  return typeof seconds === 'number' ? new Date(seconds * 1000).toISOString() : '';
}

export function executionRow(arn, x) {
  const result = x.Result || {};
  return {key: arn, arn, status: x.Status || '', started: when(x.StartTime), ended: when(x.EndTime),
    transferred: x.FilesTransferred ?? 0, bytes: x.BytesWritten ?? 0, verified: x.FilesVerified ?? 0, skipped: x.FilesSkipped ?? 0,
    error: [result.ErrorCode, result.ErrorDetail].filter(Boolean).join(': ')};
}

export const active = status => status === 'LAUNCHING' || status === 'QUEUED';
