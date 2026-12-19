// Pure helpers for the Amazon GameLift Servers builds, Anywhere fleets and
// computes panel.
export const TARGET = 'GameLift.';
export const PAGE = 10;
export const OPERATING_SYSTEMS = ['AMAZON_LINUX_2023', 'WINDOWS_2022', 'WINDOWS_2016', 'AMAZON_LINUX_2', 'AMAZON_LINUX', 'WINDOWS_2012'];
export const ROLE_ARN = /^arn:aws:iam::[0-9]{12}:role\/.+$/;
const CONTROL = /[\u0000-\u001f\u007f]/;

const text = value => String(value ?? '').trim();

// An empty body (for example an unexpected 204) is an empty object, never a crash.
export function parseBody(raw) {
  const value = String(raw ?? '').trim();
  return value ? JSON.parse(value) : {};
}

export async function call(request, region, operation, input, signal) {
  const response = await request('/', {method: 'POST', signal, headers: {'Content-Type': 'application/x-amz-json-1.1',
    'X-Amz-Target': TARGET + operation, 'X-Simulator-Service': 'gamelift', 'X-Simulator-Region': region}, body: JSON.stringify(input)});
  const body = parseBody(await response.text());
  if (!response.ok) throw Error(body.message || body.Message || 'HTTP ' + response.status);
  return body;
}

// Returns {body} for CreateBuild, or {error} naming the first problem.
export function buildBody(form) {
  const name = text(form.name), version = text(form.version), bucket = text(form.bucket), key = text(form.key), role = text(form.role);
  const os = form.os || OPERATING_SYSTEMS[0];
  if (!name) return {error: 'Enter a build name.'};
  if (CONTROL.test(String(form.name ?? '') + String(form.version ?? '') + String(form.key ?? ''))) return {error: 'Names, versions and keys cannot contain control characters.'};
  if (!bucket || bucket.includes('.')) return {error: 'Enter a local S3 bucket whose name has no dot.'};
  if (!key) return {error: 'Enter the key of the build zip file.'};
  if (!ROLE_ARN.test(role)) return {error: 'Enter the ARN of an IAM role that trusts gamelift.amazonaws.com.'};
  if (!OPERATING_SYSTEMS.includes(os)) return {error: 'Choose an operating system.'};
  const body = {Name: name, OperatingSystem: os, StorageLocation: {Bucket: bucket, Key: key, RoleArn: role}};
  if (version) body.Version = version;
  return {body};
}

// Returns {body} for an Anywhere CreateFleet, or {error}.
export function fleetBody(form) {
  const name = text(form.name), cost = text(form.cost);
  const locations = [...new Set(String(form.locations ?? '').split(',').map(text).filter(Boolean))];
  if (!name || CONTROL.test(String(form.name))) return {error: 'Enter a fleet name without control characters.'};
  if (!locations.length || locations.some(l => !/^custom-[A-Za-z0-9-]+$/.test(l))) return {error: 'Enter one or more custom locations, separated by commas.'};
  if (locations.length > 10) return {error: 'A fleet has at most 10 locations.'};
  const body = {Name: name, ComputeType: 'ANYWHERE', Locations: locations.map(Location => ({Location}))};
  if (cost) {
    if (!/^\d{1,5}(?:\.\d{1,5})?$/.test(cost)) return {error: 'Enter the hourly cost as a number such as 0.25.'};
    body.AnywhereConfiguration = {Cost: cost};
  }
  return {body};
}

// Returns {body} for RegisterCompute on the given fleet, or {error}.
export function computeBody(fleet, form) {
  const name = text(form.name), ip = text(form.ip), location = text(form.location);
  if (!fleet) return {error: 'Choose a fleet first.'};
  if (!/^[a-zA-Z0-9-]+(\/[a-zA-Z0-9-]+)?$/.test(name)) return {error: 'Enter a compute name of letters, digits and hyphens.'};
  if (!/^[0-9A-Fa-f:.]+$/.test(ip)) return {error: 'Enter the IP address of the compute.'};
  if (!location) return {error: 'Choose a location of the fleet.'};
  return {body: {FleetId: fleet, ComputeName: name, IpAddress: ip, Location: location}};
}

// Seconds since the epoch (JSON 1.1 timestamps) to an ISO string.
export function when(seconds) {
  return typeof seconds === 'number' ? new Date(seconds * 1000).toISOString() : '';
}

// A paged list. tokens[0] is always undefined (the first page has no token);
// a returned NextToken is stored at the next page's index.
export const emptyPages = Object.freeze({items: [], tokens: [undefined], page: 0});

export function pageInput(base, pages, index, limit = PAGE) {
  const input = {...base, Limit: limit};
  if (pages.tokens[index]) input.NextToken = pages.tokens[index];
  return input;
}

export function storeToken(tokens, index, next) {
  const out = tokens.slice(0, index + 1);
  if (next) out[index + 1] = next;
  return out;
}

export function acceptList(pages, index, items, next) {
  return {items, page: index, tokens: storeToken(pages.tokens, index, next)};
}

// The open fleet and its computes. epoch grows on every fleet change, so a
// response requested for another fleet (or before a change) is dropped.
export const emptyFleetView = Object.freeze({fleet: '', locations: [], computes: emptyPages, epoch: 0, error: ''});

// Selecting another fleet drops the previous fleet's locations, computes,
// page tokens and error at once.
export function switchFleet(view, fleet) {
  return {fleet, locations: [], computes: emptyPages, epoch: view.epoch + 1, error: ''};
}

export function computeRequest(view, index) {
  return {fleet: view.fleet, epoch: view.epoch, index, input: pageInput({FleetId: view.fleet}, view.computes, index)};
}

// Applies a compute page only to the view it was requested for.
export function acceptComputes(view, request, items, next) {
  if (view.epoch !== request.epoch || view.fleet !== request.fleet) return view;
  return {...view, computes: acceptList(view.computes, request.index, items, next), error: ''};
}

export function acceptLocations(view, request, locations) {
  if (view.epoch !== request.epoch || view.fleet !== request.fleet) return view;
  return {...view, locations};
}

// A failed load is shown only for the fleet it was requested for.
export function rejectFleet(view, request, message) {
  if (view.epoch !== request.epoch || view.fleet !== request.fleet) return view;
  return {...view, error: message};
}

export function locationNames(body) {
  return (body.LocationAttributes || []).map(a => a.LocationState?.Location).filter(Boolean);
}
