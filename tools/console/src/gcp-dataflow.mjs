const endpoint = '/_simulator/providers/gcp/dataflow/v1b3';
const identifier = /^[a-z](?:[a-z0-9-]{0,61}[a-z0-9])?$/;

// Discovery is presentation only. The service checks its owner on every request.
export function dataflowScope(value) {
  return value?.console === true && value.endpoint === endpoint && value.reference === '/_simulator/docs/gcp-dataflow.html'
    && typeof value.project === 'string' && identifier.test(value.project)
    && Array.isArray(value.locations) && value.locations.length > 0
    && value.locations.every(location => typeof location === 'string' && identifier.test(location)) ? value : null;
}

// stateOf is the state of a job without the prefix of the API.
export const stateOf = job => job.currentState.replace('JOB_STATE_', '');
export const cancellable = job => ['QUEUED', 'RUNNING'].includes(stateOf(job));

// counterOf names a metric: its step or collection, then the counter.
export function counterOf({name}) {
  const subject = name.context?.output_user_name || name.context?.step;
  return (subject ? subject + ' ' : '') + name.name;
}

export function dataflow(request, scope, location) {
  const base = endpoint + '/projects/' + scope.project + '/locations/' + location;
  async function call(path, signal, method = 'GET', body) {
    const response = await request(base + path, {method, signal, redirect: 'error',
      ...(body && {headers: {'Content-Type': 'application/json'}, body: JSON.stringify(body)})});
    return response.json();
  }
  async function pages(path, member, signal) {
    const all = [];
    let token = '';
    do {
      const page = await call(path + '?pageToken=' + encodeURIComponent(token), signal);
      all.push(...page[member] || []);
      token = page.nextPageToken || '';
    } while (token);
    return all;
  }
  return {
    list: signal => pages('/jobs', 'jobs', signal),
    async get(id, signal) {
      const job = await call('/jobs/' + id, signal);
      const messages = await pages('/jobs/' + id + '/messages', 'jobMessages', signal);
      const {metrics} = await call('/jobs/' + id + '/metrics', signal);
      return {job, messages, metrics};
    },
    // launch returns the ID of the job.
    async launch({name, inputFile, output}, signal) {
      const template = encodeURIComponent('gs://dataflow-templates-' + location + '/latest/Word_Count');
      const {job} = await call('/templates:launch?gcsPath=' + template, signal, 'POST', {jobName: name, parameters: {inputFile, output}});
      return job.id;
    },
    cancel: (id, signal) => call('/jobs/' + id, signal, 'PUT', {requestedState: 'JOB_STATE_CANCELLED'}),
  };
}
