// Native Amazon MWAA calls for the worker capacity of one environment. The
// limits are the simulator's: 25 workers per environment is the default
// service quota the engine enforces, and an update is only stored (the
// environment stays CREATING because nothing provisions Airflow).
export const mwaaEnvironmentOperations = ['GetEnvironment', 'UpdateEnvironment'];
export const mwaaWorkerQuota = 25;
export const mwaaStrategies = ['FORCED', 'GRACEFUL'];

const environmentName = /^[a-zA-Z][0-9a-zA-Z_-]{0,79}$/;
const statuses = ['CREATING', 'CREATE_FAILED', 'AVAILABLE', 'UPDATING', 'DELETING', 'DELETED', 'UNAVAILABLE', 'UPDATE_FAILED', 'ROLLING_BACK', 'CREATING_SNAPSHOT', 'PENDING', 'MAINTENANCE'];

// The environment of a GetEnvironment detail row of the selected Region that
// this panel can address, or null.
export function mwaaEnvironment(service, resource, detail, region) {
  if (service?.model !== 'mwaa' || resource?.kind !== 'environment' ||
      !mwaaEnvironmentOperations.every(operation => service.operations?.includes(operation))) return null;
  const name = detail?.Name, arn = detail?.Arn;
  if (typeof name !== 'string' || !environmentName.test(name) || typeof arn !== 'string') return null;
  const parts = arn.split(':');
  if (parts.length !== 6 || parts[0] !== 'arn' || parts[2] !== 'airflow' || parts[3] !== region ||
      !/^[0-9]{12}$/.test(parts[4]) || parts[5] !== 'environment/' + name) return null;
  return {name, arn};
}

const whole = value => /^[0-9]{1,9}$/.test(String(value).trim()) ? Number(value) : NaN;

// Reasons a worker range cannot be sent, or '' when it can. An empty value
// leaves the stored member alone, as UpdateEnvironment does.
export function capacityProblem(minimum, maximum, current) {
  const supplied = {MinWorkers: String(minimum ?? '').trim(), MaxWorkers: String(maximum ?? '').trim()};
  if (!supplied.MinWorkers && !supplied.MaxWorkers) return 'empty';
  const next = {MinWorkers: Number(current?.MinWorkers), MaxWorkers: Number(current?.MaxWorkers)};
  for (const key of Object.keys(supplied)) {
    if (!supplied[key]) continue;
    const value = whole(supplied[key]);
    if (!Number.isInteger(value) || value < 1) return 'integer';
    if (value > mwaaWorkerQuota) return 'quota';
    next[key] = value;
  }
  return Number.isFinite(next.MinWorkers) && Number.isFinite(next.MaxWorkers) && next.MinWorkers > next.MaxWorkers ? 'range' : '';
}

export function updateInput(name, minimum, maximum, strategy) {
  const input = {};
  if (String(minimum ?? '').trim()) input.MinWorkers = whole(minimum);
  if (String(maximum ?? '').trim()) input.MaxWorkers = whole(maximum);
  if (strategy) {
    if (!mwaaStrategies.includes(strategy)) throw Error('Unknown worker replacement strategy.');
    input.WorkerReplacementStrategy = strategy;
  }
  return input;
}

async function send(request, region, name, method, input, signal) {
  if (!environmentName.test(name)) throw Error('Invalid environment name.');
  const init = {method, signal, redirect: 'error', headers: {'X-Simulator-Service': 'airflow', 'X-Simulator-Region': region}};
  if (input) {
    init.headers['Content-Type'] = 'application/json';
    init.body = JSON.stringify(input);
  }
  const response = await request('/environments/' + encodeURIComponent(name), init);
  const text = await response.text();
  // A success may carry no body (HTTP 204 or an empty 200).
  let output = {};
  if (text) {
    try { output = JSON.parse(text); } catch { throw Error('MWAA returned an unreadable response.'); }
  }
  if (!response.ok) throw Error(typeof output?.message === 'string' && output.message ? output.message : 'MWAA returned HTTP ' + response.status + '.');
  return output;
}

export async function readEnvironment(request, region, name, signal) {
  const environment = (await send(request, region, name, 'GET', null, signal)).Environment;
  if (!environment || environment.Name !== name || !statuses.includes(environment.Status)) throw Error('Invalid MWAA environment.');
  return environment;
}

// Sends the update and returns the environment as the simulator now holds it.
export async function updateEnvironment(request, region, name, input, signal) {
  await send(request, region, name, 'PATCH', input, signal);
  return readEnvironment(request, region, name, signal);
}
