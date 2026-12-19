// Native Amazon Macie calls. A classification job runs inside the request
// that creates it, over the objects of local S3 buckets, with the custom data
// identifiers it names; its findings are read back with ListFindings and
// GetFindings. Nothing here is computed in the browser.
export const macieOperations = ['CreateClassificationJob', 'ListClassificationJobs', 'DescribeBuckets', 'ListFindings', 'GetFindings', 'ListCustomDataIdentifiers'];
const maxPages = 200;
const findingBatch = 50; // GetFindings takes at most 50 identifiers

// Whether the selected service is the one this panel drives.
export function maciePanel(service) {
  return service?.model === 'macie2' && macieOperations.every(operation => service.operations?.includes(operation));
}

// An empty body is a valid answer (HTTP 200 without content or 204). A body
// that is not a JSON object is marked so the caller reports the status.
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

// One REST-JSON operation, returning its decoded output.
export async function macieCall(request, region, method, path, input, signal) {
  const response = await request(path, {method, signal, redirect: 'error', body: input === undefined ? undefined : JSON.stringify(input),
    headers: {'Content-Type': 'application/json', 'X-Simulator-Service': 'macie2', 'X-Simulator-Region': region}});
  const body = readBody(await response.text());
  if (!response.ok || body.unreadable) throw Error(errorMessage(response.status, body));
  return body;
}

// Follows nextToken until the list ends, so the console shows what the API lists.
export async function maciePages(request, region, path, input, member, signal) {
  const items = [];
  let token;
  for (let page = 0; page < maxPages; page++) {
    const output = await macieCall(request, region, 'POST', path, token ? {...input, nextToken: token} : input, signal);
    if (!Array.isArray(output[member])) throw Error('Unexpected response from ' + path + '.');
    items.push(...output[member]);
    token = output.nextToken;
    if (!token) return items;
  }
  throw Error(path + ' did not finish within ' + maxPages + ' pages.');
}

export const listJobs = (request, region, signal) => maciePages(request, region, '/jobs/list', {}, 'items', signal);
export const listBuckets = (request, region, signal) => maciePages(request, region, '/datasources/s3', {}, 'buckets', signal);
export const listIdentifiers = (request, region, signal) => maciePages(request, region, '/custom-data-identifiers/list', {}, 'items', signal);

// The findings of one job: every identifier ListFindings returns for the job,
// then the findings themselves in batches of 50.
export async function jobFindings(request, region, jobId, signal) {
  const criteria = {findingCriteria: {criterion: {'classificationDetails.jobId': {eq: [jobId]}}}};
  const ids = await maciePages(request, region, '/findings', criteria, 'findingIds', signal);
  const findings = [];
  for (let at = 0; at < ids.length; at += findingBatch) {
    const output = await macieCall(request, region, 'POST', '/findings/describe', {findingIds: ids.slice(at, at + findingBatch)}, signal);
    if (!Array.isArray(output.findings)) throw Error('Unexpected response from /findings/describe.');
    findings.push(...output.findings);
  }
  return findings;
}

// One row per finding, from the members the API returned.
export function findingRow(finding) {
  const result = finding?.classificationDetails?.result?.customDataIdentifiers ?? {};
  const detections = Array.isArray(result.detections) ? result.detections : [];
  return {
    id: String(finding?.id ?? ''),
    object: String(finding?.resourcesAffected?.s3Object?.path ?? ''),
    severity: String(finding?.severity?.description ?? ''),
    occurrences: Number.isFinite(result.totalCount) ? result.totalCount : 0,
    identifiers: detections.map(d => d.name + ' (' + d.count + ')').join(', '),
    lines: detections.flatMap(d => (d.occurrences?.lineRanges ?? []).map(r => r.start === r.end ? String(r.start) : r.start + '-' + r.end)).join(', '),
  };
}

export function validJobName(value) {
  const name = String(value ?? '');
  return name.length >= 1 && [...name].length <= 500;
}

// The only job the simulator runs: one time, custom data identifiers only,
// named buckets of the simulator account.
export function jobInput(name, account, buckets, identifiers, token) {
  if (!validJobName(name)) throw Error('A job name contains 1-500 characters.');
  if (!buckets.length) throw Error('Choose at least one bucket.');
  if (!identifiers.length || identifiers.length > 30) throw Error('Choose 1 to 30 custom data identifiers.');
  return {clientToken: token, jobType: 'ONE_TIME', name, managedDataIdentifierSelector: 'NONE', customDataIdentifierIds: [...identifiers],
    s3JobDefinition: {bucketDefinitions: [{accountId: account, buckets: [...buckets]}]}};
}

export function createJob(request, region, input, signal) {
  return macieCall(request, region, 'POST', '/jobs', input, signal);
}

// Loads one list into its own state. A later load of the same section aborts
// the earlier one, and only the latest load may change the state, so an old
// answer that arrives last is dropped. Each section keeps its own error.
export function sectionLoader(load, apply) {
  let turn = 0, controller = null;
  const run = async (...args) => {
    controller?.abort();
    const mine = ++turn, own = controller = new AbortController();
    apply({items: null, error: null, key: args[0] ?? null});
    try {
      const items = await load(own.signal, ...args);
      if (mine === turn) apply({items, error: null, key: args[0] ?? null});
    } catch (error) {
      if (mine === turn) apply({items: [], error: error.message, key: args[0] ?? null});
    }
  };
  run.stop = () => {turn++; controller?.abort();};
  return run;
}
