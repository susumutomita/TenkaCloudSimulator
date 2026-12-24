// Native Amazon Comprehend Medical job calls. A PHIDetection job has ended when
// its start answers; a job of any other type is recorded as FAILED with the
// reason, because the simulator has no clinical model. Stop is always refused.
export const medicalTarget = 'ComprehendMedical_20181030';
export const medicalJobTypes = ['EntitiesDetectionV2', 'PHIDetection', 'ICD10CMInference', 'RxNormInference', 'SNOMEDCTInference'];
export const medicalOperations = medicalJobTypes.flatMap(type => ['Start' + type + 'Job', 'Describe' + type + 'Job', 'List' + type + 'Jobs']);
// The pinned model's patterns: S3Bucket keeps its character class (the
// lookahead excludes nothing), IamRoleArn as written.
const bucket = /^[0-9a-z.\-_]{3,63}$/;
const role = /^arn:aws(-[^:]+)?:iam::[0-9]{12}:role\/.+$/;
const jobName = /^[\p{L}\p{Z}\p{N}_.:/=+\-%@]{1,256}$/u;
const maxPages = 200;

export function medicalPanel(service) {
  return service?.model === 'comprehendmedical' && medicalOperations.every(operation => service.operations?.includes(operation));
}

export function validBucket(value) { return bucket.test(String(value ?? '')); }
export function validKey(value) { const text = String(value ?? ''); return text.length <= 1024 && !text.includes('//'); }
export function validRole(value) { const text = String(value ?? ''); return text.length >= 20 && text.length <= 2048 && role.test(text); }
export function validJobName(value) { return value === '' || value === undefined || jobName.test(String(value)); }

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

export async function medicalCall(request, region, operation, input, signal) {
  const response = await request('/', {method: 'POST', signal, redirect: 'error', body: JSON.stringify(input ?? {}),
    headers: {'Content-Type': 'application/x-amz-json-1.1', 'X-Amz-Target': medicalTarget + '.' + operation, 'X-Simulator-Service': 'comprehendmedical', 'X-Simulator-Region': region}});
  const body = readBody(await response.text());
  if (!response.ok || body.unreadable) throw Error(errorMessage(response.status, body));
  return body;
}

// Lists every job of one type, following each NextToken the API returns.
export async function medicalJobs(request, region, type, signal) {
  const items = [];
  let token;
  for (let page = 0; page < maxPages; page++) {
    const output = await medicalCall(request, region, 'List' + type + 'Jobs', token ? {NextToken: token} : {}, signal);
    const list = output.ComprehendMedicalAsyncJobPropertiesList;
    if (!Array.isArray(list)) throw Error('Unexpected List' + type + 'Jobs response.');
    items.push(...list);
    token = output.NextToken;
    if (!token) return items;
  }
  throw Error('List' + type + 'Jobs did not finish within ' + maxPages + ' pages.');
}

export function startInput(form) {
  const {inputBucket, inputKey, outputBucket, outputKey, roleArn, name} = form;
  if (!validBucket(inputBucket) || !validBucket(outputBucket)) throw Error('Invalid bucket name.');
  if (!validKey(inputKey) || !validKey(outputKey)) throw Error('Invalid S3 key.');
  if (!validRole(roleArn)) throw Error('Invalid role ARN.');
  if (!validJobName(name)) throw Error('Invalid job name.');
  const input = {InputDataConfig: {S3Bucket: inputBucket}, OutputDataConfig: {S3Bucket: outputBucket}, DataAccessRoleArn: roleArn, LanguageCode: 'en'};
  if (inputKey) input.InputDataConfig.S3Key = inputKey;
  if (outputKey) input.OutputDataConfig.S3Key = outputKey;
  if (name) input.JobName = name;
  return input;
}

export function formatTime(seconds) {
  return typeof seconds === 'number' ? new Date(seconds * 1000).toISOString() : '-';
}

// The panel state. The job list, the job detail and the start form each keep
// their own error. Changing the job type or the job aborts the load for the
// previous selection and drops its answer if it still arrives. A start is not
// aborted, so after dispose its answer is neither reported nor followed by a
// reload.
export class MedicalJobsView {
  constructor(request, region, notify) {
    this.request = request;
    this.region = region;
    this.notify = notify ?? (() => {});
    this.state = {type: medicalJobTypes[0], jobs: null, listError: null, jobId: null, detail: null, detailError: null,
      starting: false, started: null, startError: null};
    this.list = null;
    this.describe = null;
    this.disposed = false;
  }

  set(patch) {
    this.state = {...this.state, ...patch};
    if (!this.disposed) this.notify(this.state);
  }

  dispose() {
    this.disposed = true;
    this.list?.abort();
    this.describe?.abort();
  }

  async load() {
    this.list?.abort();
    const controller = new AbortController();
    this.list = controller;
    const type = this.state.type;
    this.set({jobs: null, listError: null});
    try {
      const jobs = await medicalJobs(this.request, this.region, type, controller.signal);
      if (this.list === controller && this.state.type === type) this.set({jobs});
    } catch (error) {
      if (this.list === controller && this.state.type === type) this.set({jobs: [], listError: error.message});
    }
  }

  selectType(type) {
    if (!medicalJobTypes.includes(type) || type === this.state.type) return Promise.resolve();
    this.describe?.abort();
    this.describe = null;
    this.set({type, jobId: null, detail: null, detailError: null, started: null, startError: null});
    return this.load();
  }

  async selectJob(jobId) {
    this.describe?.abort();
    const controller = new AbortController();
    this.describe = controller;
    const type = this.state.type;
    this.set({jobId, detail: null, detailError: null});
    try {
      const output = await medicalCall(this.request, this.region, 'Describe' + type + 'Job', {JobId: jobId}, controller.signal);
      if (this.describe === controller && this.state.type === type && this.state.jobId === jobId) this.set({detail: output.ComprehendMedicalAsyncJobProperties ?? null});
    } catch (error) {
      if (this.describe === controller && this.state.type === type && this.state.jobId === jobId) this.set({detailError: error.message});
    }
  }

  async start(form) {
    const type = this.state.type;
    this.set({starting: true, started: null, startError: null});
    try {
      const output = await medicalCall(this.request, this.region, 'Start' + type + 'Job', startInput(form));
      if (this.disposed || this.state.type !== type) return;
      this.set({started: output.JobId});
      await this.load();
    } catch (error) {
      if (this.state.type === type) this.set({startError: error.message});
    } finally {
      this.set({starting: false});
    }
  }
}
