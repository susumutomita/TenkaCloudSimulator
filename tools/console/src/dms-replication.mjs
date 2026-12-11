// Requests and pure helpers of the AWS Database Migration Service panel. The
// panel sends the same JSON 1.1 operations an SDK sends. A full load copies
// CSV rows between two local S3 buckets; nothing connects to a database.

export const dmsOperations = ['DescribeReplicationInstances', 'DescribeEndpoints', 'DescribeReplicationTasks', 'StartReplicationTask', 'DescribeTableStatistics',
  'DescribeReplications', 'StartReplication', 'DescribeReplicationTableStatistics'];
export const taskStartTypes = ['start-replication', 'resume-processing', 'reload-target'];
export const replicationStartTypes = ['start-replication', 'reload-target'];

export function dmsRequest(operation, region, input) {
  if (!dmsOperations.includes(operation)) throw Error('Unknown DMS panel operation.');
  return {path: '/', options: {method: 'POST', headers: {'Content-Type': 'application/x-amz-json-1.1',
    'X-Simulator-Region': region, 'X-Amz-Target': 'AmazonDMSv20160101.' + operation}, body: JSON.stringify(input ?? {})}};
}

// parseBody accepts an empty body (an HTTP 204 or a bare 200) as an empty object.
export function parseBody(text) {
  if (!text || !text.trim()) return {};
  const body = JSON.parse(text);
  if (body === null || typeof body !== 'object' || Array.isArray(body)) throw Error('Invalid DMS response.');
  return body;
}

// dmsCall returns the parsed body; a failure throws an Error with the
// service's error code and message.
export async function dmsCall(request, region, operation, input, signal) {
  const {path, options} = dmsRequest(operation, region, input);
  const response = await request(path, {...options, signal, redirect: 'error'});
  const body = parseBody(await response.text());
  if (response.ok === false) {
    const failure = Error(body.message || body.Message || 'HTTP ' + response.status);
    failure.code = String(body.__type ?? '').split('#').pop();
    throw failure;
  }
  return body;
}

// dmsPage loads one page of a Describe operation. A Describe list that
// matches nothing answers ResourceNotFoundFault, which is an empty first page;
// for the statistics of one resource (scope given) it stays an error.
export async function dmsPage(request, region, operation, member, marker, signal, scope) {
  let output;
  try {
    output = await dmsCall(request, region, operation, {...(scope ?? {}), MaxRecords: 20, ...(marker ? {Marker: marker} : {})}, signal);
  } catch (cause) {
    if (cause.code === 'ResourceNotFoundFault' && !marker && !scope) return {items: [], marker: undefined};
    throw cause;
  }
  if (!Array.isArray(output[member])) throw Error('Invalid DMS list response.');
  return {items: output[member], marker: typeof output.Marker === 'string' && output.Marker ? output.Marker : undefined};
}

// Page bookkeeping: the first page is tokenless and the Marker a page returns
// is stored at the next page's index, so Previous reuses the stored token.
export function firstPager() { return {index: 0, tokens: [undefined]}; }

export function nextPager(pager, marker) {
  if (!marker) return pager;
  const tokens = pager.tokens.slice(0, pager.index + 1);
  tokens[pager.index + 1] = marker;
  return {index: pager.index + 1, tokens};
}

export function previousPager(pager) { return pager.index === 0 ? pager : {...pager, index: pager.index - 1}; }
export function currentToken(pager) { return pager.tokens[pager.index]; }

// latestOnly hands out tickets; only the newest ticket is current, so a
// response that resolves after a newer request is dropped.
export function latestOnly() {
  let newest = 0;
  return {begin() { const ticket = ++newest; return () => ticket === newest; }};
}

// Epoch seconds on the wire to an ISO string; anything else is not a time.
export function dmsTime(value) {
  if (typeof value !== 'number' || !Number.isFinite(value) || value < 0) return '';
  return new Date(Math.round(value * 1000)).toISOString();
}

export function instanceRow(item) {
  return {id: item.ReplicationInstanceArn, name: item.ReplicationInstanceIdentifier ?? '', klass: item.ReplicationInstanceClass ?? '',
    status: item.ReplicationInstanceStatus ?? '', version: item.EngineVersion ?? '', created: dmsTime(item.InstanceCreateTime)};
}

export function endpointRow(item) {
  const s3 = item.S3Settings ?? {};
  return {id: item.EndpointArn, name: item.EndpointIdentifier ?? '', type: item.EndpointType ?? '', engine: item.EngineName ?? '',
    location: s3.BucketName ? 's3://' + s3.BucketName + '/' + (s3.BucketFolder ? s3.BucketFolder.replace(/^\/+|\/+$/g, '') + '/' : '') : '',
    role: s3.ServiceAccessRoleArn ?? '', status: item.Status ?? ''};
}

export function taskRow(item) {
  const stats = item.ReplicationTaskStats ?? {};
  return {id: item.ReplicationTaskArn, name: item.ReplicationTaskIdentifier ?? '', status: item.Status ?? '', type: item.MigrationType ?? '',
    stop: item.StopReason ?? '', failure: item.LastFailureMessage ?? '', progress: typeof stats.FullLoadProgressPercent === 'number' ? stats.FullLoadProgressPercent + '%' : '',
    loaded: stats.TablesLoaded ?? 0, errored: stats.TablesErrored ?? 0, started: dmsTime(item.ReplicationTaskStartDate), ran: !!item.ReplicationTaskStats};
}

export function replicationRow(item) {
  const stats = item.ReplicationStats ?? {};
  return {id: item.ReplicationConfigArn, name: item.ReplicationConfigIdentifier ?? '', status: item.Status ?? '', stop: item.StopReason ?? '',
    failure: (item.FailureMessages ?? []).join(' '), progress: typeof stats.FullLoadProgressPercent === 'number' ? stats.FullLoadProgressPercent + '%' : '',
    loaded: stats.TablesLoaded ?? 0, errored: stats.TablesErrored ?? 0, ran: item.Status !== 'created'};
}

export function tableRow(item) {
  return {id: (item.SchemaName ?? '') + '.' + (item.TableName ?? ''), schema: item.SchemaName ?? '', table: item.TableName ?? '', state: item.TableState ?? '',
    rows: item.FullLoadRows ?? 0, started: dmsTime(item.FullLoadStartTime), ended: dmsTime(item.FullLoadEndTime), updated: dmsTime(item.LastUpdateTime)};
}

// startTypes lists the start types a resource can use now: start-replication
// only before the first run; later a task resumes or reloads and a
// serverless full-load replication reloads.
export function startTypes(kind, ran) {
  if (!ran) return ['start-replication'];
  return kind === 'task' ? ['resume-processing', 'reload-target'] : ['reload-target'];
}

export function startInput(kind, arn, type) {
  if (!arn || !startTypes(kind, true).concat('start-replication').includes(type)) throw Error('Invalid start request.');
  return kind === 'task' ? {ReplicationTaskArn: arn, StartReplicationTaskType: type} : {ReplicationConfigArn: arn, StartReplicationType: type};
}
