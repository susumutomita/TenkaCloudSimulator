import {call, collectPages, PAGE_SIZE, withToken} from './m2-versions.mjs';

export function parameters(text) {
  if (!text.trim()) return {};
  try {
    const value = JSON.parse(text);
    if (value && typeof value === 'object' && !Array.isArray(value) &&
        Object.values(value).every(item => typeof item === 'string')) return value;
  } catch {}
  return null;
}

export const unfinished = job => ['Submitting', 'Running', 'Holding', 'Dispatching', 'Cancelling'].includes(job.status);

export function batchAPI(request, region, applicationId) {
  const root = '/applications/' + encodeURIComponent(applicationId);
  const read = (path, signal) => call(request, region, 'GET', path, signal);
  const post = (path, body, signal) => call(request, region, 'POST', root + path, signal, body);
  const list = (path, member) => async (token, signal) => {
    const result = await read(withToken(root + path, token, PAGE_SIZE), signal);
    return {items: result[member] || [], next: result.nextToken || undefined};
  };
  const options = (path, member) => async (_, signal) => ({
    items: await collectPages(token => read(withToken(path, token), signal), member),
  });
  return {
    application: async (_, signal) => ({items: [await read(root, signal)]}),
    // The execution API identifies the job by file name on the current deployment.
    // A different deployment may have a different program with the same name.
    current: async (expected, signal) => {
      const app = await read(root, signal);
      signal.throwIfAborted();
      return app.applicationId === applicationId && expected.applicationId === applicationId &&
        app.status === expected.status && app.environmentId === expected.environmentId &&
        app.deployedVersion?.applicationVersion === expected.deployedVersion?.applicationVersion;
    },
    environments: options('/environments', 'environments'),
    files: options(root + '/batch-job-definitions', 'batchJobDefinitions'),
    deployments: list('/deployments', 'deployments'),
    executions: list('/batch-job-executions', 'batchJobExecutions'),
    deploy: (applicationVersion, environmentId, signal) => post('/deployments', {applicationVersion, environmentId}, signal),
    start: signal => post('/start', {}, signal),
    stop: signal => post('/stop', {}, signal),
    run: (fileName, jobParams, signal) => post('/batch-job', {
      batchJobIdentifier: {fileBatchJobIdentifier: {fileName}}, jobParams,
    }, signal),
    cancel: (executionId, signal) => post('/batch-job-executions/' + encodeURIComponent(executionId) + '/cancel', {}, signal),
  };
}
