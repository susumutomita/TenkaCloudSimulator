// Pure helpers for the AWS IoT FleetWise campaign panel. GetCampaign and
// UpdateCampaign are JSON 1.0 calls with the service's own target prefix.
export const TARGET = 'IoTAutobahnControlPlane.';
export const fleetWiseCampaignOperations = ['GetCampaign', 'UpdateCampaign'];
const campaignName = /^[a-zA-Z\d\-_:]{1,100}$/;

// The status moves UpdateCampaign accepts; every other move is refused by the
// simulator, so the panel offers only these.
const moves = {WAITING_FOR_APPROVAL: ['APPROVE'], RUNNING: ['SUSPEND'], SUSPENDED: ['RESUME']};
export function campaignActions(status) {
  return moves[status] ?? [];
}

export function campaignNamed(detail) {
  return typeof detail?.name === 'string' && campaignName.test(detail.name);
}

// Timestamps are epoch seconds on the wire. Anything that is not a finite
// date renders as a dash instead of throwing.
export function campaignTime(value) {
  const seconds = typeof value === 'number' ? value : NaN;
  const date = new Date(seconds * 1000);
  return Number.isFinite(seconds) && !Number.isNaN(date.getTime()) ? date.toISOString() : '-';
}

// campaignError names the service's error code with its message. Denials are
// HTTP 400 AccessDeniedException in this API, so the code is shown, not a
// label guessed from the status.
export function campaignError(status, body) {
  const code = typeof body?.__type === 'string' ? body.__type.split('#').pop() : '';
  const message = typeof body?.message === 'string' && body.message ? body.message : '';
  return (code || 'IoT FleetWise error') + ' (HTTP ' + status + ')' + (message ? ': ' + message : '.');
}

export async function fleetWiseCall(request, region, operation, input, signal) {
  const response = await request('/', {method: 'POST', signal, redirect: 'error', headers: {'Content-Type': 'application/x-amz-json-1.0',
    'X-Amz-Target': TARGET + operation, 'X-Simulator-Service': 'iotfleetwise', 'X-Simulator-Region': region}, body: JSON.stringify(input)});
  const text = await response.text();
  let body = {};
  if (text.trim()) {
    try { body = JSON.parse(text); } catch { body = null; }
  }
  if (response.ok === false) throw Error(campaignError(response.status, body));
  if (body === null || typeof body !== 'object' || Array.isArray(body)) throw Error('IoT FleetWise returned an unreadable response.');
  return body;
}

// readCampaign returns the campaign GetCampaign reports, refusing a body
// without the name and status the panel depends on.
export async function readCampaign(request, region, name, signal) {
  const body = await fleetWiseCall(request, region, 'GetCampaign', {name}, signal);
  if (body.name !== name || typeof body.status !== 'string') throw Error('IoT FleetWise returned an unreadable campaign.');
  const signals = Array.isArray(body.signalsToCollect) ? body.signalsToCollect.map(s => String(s?.name ?? '')).filter(Boolean) : [];
  return {campaign: body, facts: {name: body.name, arn: String(body.arn ?? ''), status: body.status, target: String(body.targetArn ?? ''),
    start: campaignTime(body.startTime), expiry: campaignTime(body.expiryTime), signals}};
}

// moveCampaign sends one action and returns the status the service reports.
export async function moveCampaign(request, region, name, action, signal) {
  if (!['APPROVE', 'SUSPEND', 'RESUME'].includes(action)) throw Error('Unknown campaign action.');
  const body = await fleetWiseCall(request, region, 'UpdateCampaign', {name, action}, signal);
  if (typeof body.status !== 'string') throw Error('IoT FleetWise returned no campaign status.');
  return body.status;
}
