const endpoint = '/_simulator/providers/gcp/batch/v1';
const identifier = /^[a-z](?:[a-z0-9-]{0,61}[a-z0-9])?$/;

export const cancellable = state => ['QUEUED', 'SCHEDULED', 'RUNNING'].includes(state);
export const deletable = state => state !== 'DELETION_IN_PROGRESS';

// Discovery is presentation only. The service checks its owner on every request.
export function batchScope(value) {
  return value?.console === true && value.endpoint === endpoint && value.reference === '/_simulator/docs/gcp-batch.html'
    && typeof value.project === 'string' && identifier.test(value.project)
    && Array.isArray(value.locations) && value.locations.length > 0
    && value.locations.every(location => typeof location === 'string' && identifier.test(location)) ? value : null;
}

// jobFromForm is the Job of the create form, whose fields are text.
export function jobFromForm({script, taskCount, maxRetryCount, maxRunDuration}) {
  return {taskGroups: [{taskCount, taskSpec: {
    runnables: [{script: {text: script}}], maxRetryCount: Number(maxRetryCount), maxRunDuration: maxRunDuration + 's'}}]};
}

// history lists the events of a job and of its tasks in the order of their times.
export function history(job, tasks) {
  const rows = (subject, status) => (status.statusEvents || []).map(event => ({subject, ...event}));
  return [...rows('', job.status), ...tasks.flatMap(task => rows(task.name.split('/').pop(), task.status))]
    .sort((a, b) => a.eventTime < b.eventTime ? -1 : a.eventTime > b.eventTime ? 1 : 0);
}

// exitCode is the one of the latest failed attempt of a task.
export function exitCode(task) {
  return (task.status.statusEvents || []).findLast(event => event.taskExecution)?.taskExecution.exitCode;
}

export function batch(request, scope, location) {
  const collection = endpoint + '/projects/' + scope.project + '/locations/' + location + '/jobs';
  async function call(path, signal, method = 'GET', body) {
    const response = await request(path, {method, signal, redirect: 'error',
      ...(body && {headers: {'Content-Type': 'application/json'}, body: JSON.stringify(body)})});
    return response.json();
  }
  return {
    async list(signal) {
      const jobs = [];
      let token = '';
      do {
        const page = await call(collection + '?pageSize=50&pageToken=' + encodeURIComponent(token), signal);
        jobs.push(...page.jobs);
        token = page.nextPageToken || '';
      } while (token);
      return jobs;
    },
    async get(id, signal) {
      const job = await call(collection + '/' + id, signal);
      const page = await call(collection + '/' + id + '/taskGroups/group0/tasks?pageSize=50', signal);
      return {job, tasks: page.tasks};
    },
    create: (id, job, signal) => call(collection + '?jobId=' + encodeURIComponent(id), signal, 'POST', job),
    cancel: (id, signal) => call(collection + '/' + id + ':cancel', signal, 'POST', {}),
    remove: (id, signal) => call(collection + '/' + id, signal, 'DELETE'),
  };
}
