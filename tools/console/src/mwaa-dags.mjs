// The DAGs of an Amazon MWAA environment, their runs and tasks. Everything
// goes through InvokeRestApi, the official way to the REST API of Airflow.
export const dagPage = 25, runPage = 10, taskPage = 50;

// The longest path that InvokeRestApi takes.
export const pathLimit = 64;

const segment = value => encodeURI(value);
export const dagPath = dag => '/dags/' + segment(dag);
export const runsPath = dag => dagPath(dag) + '/dagRuns';
export const tasksPath = (dag, run) => runsPath(dag) + '/' + segment(run) + '/taskInstances';

// airflow sends one request to Airflow and returns its answer.
export async function airflow(request, region, environment, {method = 'GET', path, query, body}, signal) {
  const response = await request('/restapi/' + encodeURIComponent(environment), {method: 'POST', signal,
    headers: {'Content-Type': 'application/json', 'X-Simulator-Service': 'airflow', 'X-Simulator-Region': region},
    body: JSON.stringify({Method: method, Path: path, QueryParameters: query, Body: body})});
  return (await response.json()).RestApiResponse;
}

// airflowPages reads the lists of Airflow, whose pages begin at an offset.
export function airflowPages(send, path, member, limit, query) {
  return async (offset = 0, signal) => {
    const answer = await send({path, query: {...query, limit, offset}}, signal), items = answer[member];
    return {items, next: items.length && offset + items.length < answer.total_entries ? offset + items.length : undefined};
  };
}

// How often a DAG runs, as Airflow writes it.
export function schedule(dag) {
  const {value, days, seconds} = dag.schedule_interval ?? {};
  if (value !== undefined) return value;
  if (days === undefined && seconds === undefined) return dag.timetable_description || '—';
  return [days ? days + ' d' : '', seconds ? seconds + ' s' : ''].filter(Boolean).join(' ') || '0 s';
}

const indicators = {success: 'success', failed: 'error', upstream_failed: 'error', running: 'in-progress', queued: 'pending', scheduled: 'pending', up_for_retry: 'warning', skipped: 'stopped', removed: 'stopped'};
export const indicator = state => indicators[state] ?? 'pending';
export const runEnded = run => ['success', 'failed'].includes(run.state);
export const taskEnded = task => ['success', 'failed', 'upstream_failed', 'skipped', 'removed'].includes(task.state);

// newRunId is short, because the ID is a part of the path to the tasks.
export const newRunId = now => 'r' + Math.floor(now / 1000).toString(36);

// The characters that the ID of a run of this DAG can have if its tasks are to
// be read with InvokeRestApi.
export const runIdRoom = dag => Math.max(0, pathLimit - tasksPath(dag, '').length);

// Why a run cannot be sent, or ''.
export function runProblem(id, conf) {
  if (!/^[A-Za-z0-9_.~:+-]{1,250}$/.test(id)) return 'id';
  if (id.startsWith('scheduled__')) return 'reserved';
  if (!conf.trim()) return '';
  try {
    const value = JSON.parse(conf);
    return value && typeof value === 'object' && !Array.isArray(value) ? '' : 'conf';
  } catch {
    return 'conf';
  }
}

export const runBody = (id, conf) => ({dag_run_id: id, ...(conf.trim() ? {conf: JSON.parse(conf)} : {})});
