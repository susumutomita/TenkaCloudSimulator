// Pure helpers of the Amazon GameLift Streams stream group panel.
export const SERVICE = 'gameliftstreams';
// "Regions, quotas, and limitations": the streaming locations.
export const LOCATIONS = ['us-east-1', 'us-east-2', 'us-west-2', 'ap-south-1', 'ap-northeast-2', 'ap-southeast-2',
  'ap-northeast-1', 'eu-central-1', 'eu-west-1', 'eu-west-2', 'eu-north-1', 'sa-east-1'];
// Lists are followed to the end, bounded so a server that never stops paging
// cannot hang the panel.
export const MAX_PAGES = 50;

// An empty body (204 answers) is an empty object, never a crash.
export function parseBody(raw) {
  const value = String(raw ?? '').trim();
  return value ? JSON.parse(value) : {};
}

export const groupPath = (id, suffix = '') => '/streamgroups/' + encodeURIComponent(id) + suffix;

// call sends one REST request; a refused call throws its message.
export async function call(request, region, method, path, input, signal) {
  const init = {method, signal, headers: {'X-Simulator-Service': SERVICE, 'X-Simulator-Region': region}};
  if (input !== undefined) { init.headers['Content-Type'] = 'application/json'; init.body = JSON.stringify(input); }
  const response = await request(path, init);
  const body = parseBody(await response.text());
  if (!response.ok) throw Error(body.message || body.Message || 'HTTP ' + response.status);
  return body;
}

// listAll follows NextToken: the first request carries no token and each
// returned token goes with the next one.
export async function listAll(request, region, path, signal) {
  const items = [];
  let token;
  for (let page = 0; page < MAX_PAGES; page++) {
    const body = await call(request, region, 'GET', path + (token ? '?NextToken=' + encodeURIComponent(token) : ''), undefined, signal);
    items.push(...(body.Items || []));
    if (!body.NextToken) return items;
    token = body.NextToken;
  }
  throw Error('The list did not end after ' + MAX_PAGES + ' pages.');
}

// The tenancy of a stream class: high classes host two sessions per GPU.
export const tenancy = streamClass => String(streamClass || '').endsWith('_high') ? 2 : 1;

// capacityError checks one optional capacity field against the class tenancy.
export function capacityError(streamClass, value) {
  const text = String(value ?? '').trim();
  if (text === '') return null;
  if (!/^[0-9]+$/.test(text)) return 'Enter a whole number.';
  const step = tenancy(streamClass);
  return Number(text) % step === 0 ? null : 'Enter a multiple of ' + step + ' for ' + streamClass + '.';
}

// locationBody builds one LocationConfiguration, or {error}.
export function locationBody(streamClass, form) {
  if (!LOCATIONS.includes(form.location)) return {error: 'Choose a streaming location.'};
  const config = {LocationName: form.location};
  for (const [member, value] of [['AlwaysOnCapacity', form.alwaysOn], ['OnDemandCapacity', form.onDemand]]) {
    const error = capacityError(streamClass, value);
    if (error) return {error: member + ': ' + error};
    if (String(value ?? '').trim() !== '') config[member] = Number(value);
  }
  return {body: {LocationConfigurations: [config]}};
}

// Locations not yet in the group, for the add form.
export function addableLocations(group) {
  const present = new Set((group?.LocationStates || []).map(l => l.LocationName));
  return LOCATIONS.filter(l => !present.has(l));
}

// Rows of the associated applications, the default first marked.
export function applicationRows(group, applications) {
  const byArn = new Map((applications || []).map(a => [a.Arn, a]));
  const defaultArn = group?.DefaultApplication?.Arn;
  return (group?.AssociatedApplications || []).map(arn => ({arn, id: byArn.get(arn)?.Id || arn.split('/').pop(),
    description: byArn.get(arn)?.Description || '', isDefault: arn === defaultArn}));
}

// READY applications not yet associated can be associated.
export function associable(group, applications) {
  const linked = new Set(group?.AssociatedApplications || []);
  return (applications || []).filter(a => a.Status === 'READY' && !linked.has(a.Arn));
}

// Section state for one selected group; every selection starts empty.
export function select(id) {
  return {id: id || '', status: id ? 'loading' : 'none', detail: null, error: null};
}

// loaded applies a GetStreamGroup answer; an answer for another selection is dropped.
export function loaded(state, id, detail, error) {
  if (state.id !== id) return state;
  return error ? {...state, status: 'error', detail: null, error} : {...state, status: 'loaded', detail, error: null};
}
