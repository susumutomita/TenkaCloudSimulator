// Pure helpers for the B2B Data Interchange transformer job panel.
export const TARGET = 'B2BI.';
export const JOB_ID = /^[a-zA-Z0-9_-]{25}$/;
export const TRANSFORMER_ID = /^[a-zA-Z0-9_-]{1,64}$/;

const text = value => String(value ?? '').trim();

// Returns {body} for StartTransformerJob, or {error} naming the first problem.
export function startBody(form) {
  const transformerId = text(form.transformerId), inBucket = text(form.inputBucket), inKey = text(form.inputKey);
  const outBucket = text(form.outputBucket), prefix = String(form.outputPrefix ?? '').trim();
  if (!TRANSFORMER_ID.test(transformerId)) return {error: 'Enter the transformer ID.'};
  if (inBucket.length < 3 || inBucket.length > 63 || outBucket.length < 3 || outBucket.length > 63) return {error: 'Bucket names have 3 to 63 characters.'};
  if (!inKey || inKey.endsWith('/')) return {error: 'The input key must name an object.'};
  if (prefix && !prefix.endsWith('/')) return {error: 'The output prefix must be empty or end with /.'};
  return {body: {transformerId, inputFile: {bucketName: inBucket, key: inKey}, outputLocation: {bucketName: outBucket, key: prefix}}};
}

export function lookupBody(transformerId, jobId) {
  if (!TRANSFORMER_ID.test(text(transformerId))) return {error: 'Enter the transformer ID.'};
  if (!JOB_ID.test(text(jobId))) return {error: 'A transformer job ID has 25 characters.'};
  return {body: {transformerId: text(transformerId), transformerJobId: text(jobId)}};
}

// An empty body (for example an unexpected 204) is an empty object, never a crash.
export function parseBody(raw) {
  const value = String(raw ?? '').trim();
  return value ? JSON.parse(value) : {};
}

export async function call(request, region, operation, input, signal) {
  const response = await request('/', {method: 'POST', signal, headers: {'Content-Type': 'application/x-amz-json-1.0',
    'X-Amz-Target': TARGET + operation, 'X-Simulator-Service': 'b2bi', 'X-Simulator-Region': region}, body: JSON.stringify(input)});
  const body = parseBody(await response.text());
  if (!response.ok) throw Error(body.message || body.Message || 'HTTP ' + response.status);
  return body;
}

export function jobRow(transformerId, jobId, job) {
  const files = (job.outputFiles || []).map(f => 's3://' + f.bucketName + '/' + f.key);
  return {key: transformerId + '/' + jobId, transformerId, jobId, status: job.status || '', message: job.message || '', files};
}
