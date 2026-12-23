// Native Managed Service for Apache Flink calls. The simulator stores
// applications, versions, tags and where the application code is: no Flink
// engine exists, so every application is READY and a start fails with its
// reason. Stop and the snapshot operations need a running application and are
// not offered. The in-place runtime upgrade of a READY application is offered.
export const flinkTarget = 'KinesisAnalytics_20180523';
export const flinkOperations = ['CreateApplication', 'DescribeApplication', 'ListApplications', 'UpdateApplication', 'DeleteApplication', 'ListApplicationVersions',
  'StartApplication', 'ListApplicationOperations', 'DescribeApplicationOperation'];
// SQL-1_0, FLINK-1_6, FLINK-1_8 and FLINK-1_11 cannot be created any more (AWS closed them on
// 2025-10-15 and 2024-11-05), so the simulator refuses them and the panel does not offer them.
export const flinkRuntimes = ['FLINK-1_20', 'FLINK-1_19', 'FLINK-1_18', 'FLINK-1_15', 'FLINK-1_13', 'ZEPPELIN-FLINK-3_0', 'ZEPPELIN-FLINK-2_0', 'ZEPPELIN-FLINK-1_0'];
const applicationName = /^[a-zA-Z0-9_.-]{1,128}$/;
const roleArn = /^arn:.{1,2044}$/;
const maxPages = 200;

// Whether the selected service is the one this panel drives.
export function flinkPanel(service) {
  return service?.model === 'kinesisanalyticsv2' && flinkOperations.every(operation => service.operations?.includes(operation));
}

export function validApplicationName(value) {
  return applicationName.test(String(value ?? ''));
}

export function validRole(value) {
  return roleArn.test(String(value ?? '').trim());
}

// An empty body is a valid answer (HTTP 200 without content or 204). A body
// that is not JSON is marked so the caller reports the status, not a parser error.
export function readBody(text) {
  if (!text || !text.trim()) return {};
  try {
    const body = JSON.parse(text);
    return body && typeof body === 'object' && !Array.isArray(body) ? body : {unreadable: true};
  } catch {
    return {unreadable: true};
  }
}

export function errorMessage(status, body) {
  return (body && !body.unreadable && (body.message || body.Message)) || 'HTTP ' + status;
}

// One operation, returning its decoded output.
export async function flinkCall(request, region, operation, input, signal) {
  const response = await request('/', {method: 'POST', signal, redirect: 'error', body: JSON.stringify(input ?? {}),
    headers: {'Content-Type': 'application/x-amz-json-1.1', 'X-Amz-Target': flinkTarget + '.' + operation, 'X-Simulator-Service': 'kinesisanalytics', 'X-Simulator-Region': region}});
  const body = readBody(await response.text());
  if (!response.ok || body.unreadable) throw Error(errorMessage(response.status, body));
  return body;
}

// Follows NextToken until the list ends, so the console shows what the API lists.
export async function flinkPages(request, region, operation, input, member, signal) {
  const items = [];
  let token;
  for (let page = 0; page < maxPages; page++) {
    const output = await flinkCall(request, region, operation, token ? {...input, NextToken: token} : input, signal);
    if (!Array.isArray(output[member])) throw Error('Unexpected ' + operation + ' response.');
    items.push(...output[member]);
    token = output.NextToken;
    if (!token) return items;
  }
  throw Error(operation + ' did not finish within ' + maxPages + ' pages.');
}

// The API refuses the version and operation lists for a stored SQL application
// (the model serves them for Managed Service for Apache Flink only), so such an
// application shows none instead of an error.
export function listsVersions(application) {
  return !String(application?.RuntimeEnvironment ?? '').startsWith('SQL-');
}

export async function applicationVersions(request, region, application, signal) {
  if (!listsVersions(application)) return [];
  return flinkPages(request, region, 'ListApplicationVersions', {ApplicationName: application.ApplicationName}, 'ApplicationVersionSummaries', signal);
}

// The newest start of an application with the reason it failed, as text. A
// principal without permission for the operation history sees that refusal here,
// and the rest of the panel keeps working.
export async function lastStart(request, region, application, signal) {
  if (!listsVersions(application)) return '';
  const input = {ApplicationName: application.ApplicationName};
  try {
    const [newest] = (await flinkCall(request, region, 'ListApplicationOperations', {...input, Operation: 'StartApplication', Limit: 1}, signal)).ApplicationOperationInfoList;
    if (!newest) return '';
    const start = (await flinkCall(request, region, 'DescribeApplicationOperation', {...input, OperationId: newest.OperationId}, signal)).ApplicationOperationInfoDetails;
    return [start.OperationStatus, new Date(start.EndTime * 1000).toISOString(), start.OperationFailureDetails?.ErrorInfo?.ErrorString].join(' ');
  } catch (error) {
    if (signal?.aborted) throw error;
    return error.message;
  }
}

// Studio notebooks take no application code.
export function takesCode(runtime) {
  return String(runtime ?? '').startsWith('FLINK-');
}

export function createInput(name, runtime, role, bucket, key) {
  if (!validApplicationName(name)) throw Error('Invalid application name.');
  if (!flinkRuntimes.includes(runtime)) throw Error('Unknown runtime.');
  if (!validRole(role)) throw Error('Invalid role ARN.');
  const input = {ApplicationName: name, RuntimeEnvironment: runtime, ServiceExecutionRole: role.trim()};
  if (!takesCode(runtime) || !bucket && !key) return input;
  if (!bucket || !key) throw Error('Application code needs a bucket and an object key.');
  return {...input, ApplicationConfiguration: {ApplicationCodeConfiguration: {CodeContentType: 'ZIPFILE',
    CodeContent: {S3ContentLocation: {BucketARN: 'arn:aws:s3:::' + bucket, FileKey: key}}}}};
}

// Deleting needs the CreateTimestamp that DescribeApplication reports.
export async function deleteApplication(request, region, name, signal) {
  if (!validApplicationName(name)) throw Error('Invalid application name.');
  const detail = (await flinkCall(request, region, 'DescribeApplication', {ApplicationName: name}, signal)).ApplicationDetail;
  if (typeof detail?.CreateTimestamp !== 'number') throw Error('Invalid application detail.');
  return flinkCall(request, region, 'DeleteApplication', {ApplicationName: name, CreateTimestamp: detail.CreateTimestamp}, signal);
}

// Replaces the execution role as a new application version.
export async function updateRole(request, region, name, role, signal) {
  if (!validApplicationName(name) || !validRole(role)) throw Error('Invalid application name or role ARN.');
  const detail = (await flinkCall(request, region, 'DescribeApplication', {ApplicationName: name}, signal)).ApplicationDetail;
  if (!Number.isInteger(detail?.ApplicationVersionId)) throw Error('Invalid application detail.');
  return (await flinkCall(request, region, 'UpdateApplication', {ApplicationName: name, CurrentApplicationVersionId: detail.ApplicationVersionId, ServiceExecutionRoleUpdate: role.trim()}, signal)).ApplicationDetail;
}

// Runtimes an application can be upgraded to in place: a READY Apache Flink
// application may move to any other Flink runtime AWS still accepts. Studio
// (ZEPPELIN-FLINK) and SQL applications cannot use in-place upgrades.
export function upgradeTargets(runtime) {
  const from = String(runtime ?? '');
  if (!from.startsWith('FLINK-')) return [];
  return flinkRuntimes.filter(value => value.startsWith('FLINK-') && value !== from);
}

// Upgrades the runtime as a new application version. The current version and
// runtime are read again, so the request never pairs one application's target
// with another's version.
export async function updateRuntime(request, region, name, runtime, signal) {
  if (!validApplicationName(name)) throw Error('Invalid application name.');
  const detail = (await flinkCall(request, region, 'DescribeApplication', {ApplicationName: name}, signal)).ApplicationDetail;
  if (!Number.isInteger(detail?.ApplicationVersionId) || detail.ApplicationName !== name) throw Error('Invalid application detail.');
  if (!upgradeTargets(detail.RuntimeEnvironment).includes(runtime)) throw Error('This application cannot be upgraded to ' + runtime + '.');
  return (await flinkCall(request, region, 'UpdateApplication', {ApplicationName: name, CurrentApplicationVersionId: detail.ApplicationVersionId, RuntimeEnvironmentUpdate: runtime}, signal)).ApplicationDetail;
}
