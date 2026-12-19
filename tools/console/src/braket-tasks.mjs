// Pure helpers for the Amazon Braket device and quantum task panel.
export const SV1 = 'arn:aws:braket:::device/quantum-simulator/amazon/sv1';
export const MAX_PAGES = 50;

export const headers = region => ({'Content-Type': 'application/json', 'X-Simulator-Service': 'braket', 'X-Simulator-Region': region});

// An empty body (HTTP 204 or 200 with no content) is an empty result; an
// error body carries the modeled message.
export function parseBody(status, text) {
  let body = {};
  if (text && text.trim()) {
    try { body = JSON.parse(text); } catch { throw new Error('HTTP ' + status); }
  }
  if (status < 200 || status >= 300) throw new Error(body.message || body.Message || 'HTTP ' + status);
  return body;
}

// Follows nextToken until the search ends: the first request carries no
// token, each later one the token the previous page returned.
export async function searchAll(fetchPage) {
  const rows = [];
  const seen = new Set();
  let token = '';
  for (let page = 0; page < MAX_PAGES; page++) {
    const out = (await fetchPage(token ? {filters: [], nextToken: token} : {filters: []})) || {};
    rows.push(...(Array.isArray(out.quantumTasks) ? out.quantumTasks : []));
    token = out.nextToken || '';
    if (!token) return {rows, complete: true};
    if (seen.has(token)) break;
    seen.add(token);
  }
  return {rows, complete: false};
}

// Timestamps arrive as ISO 8601 strings on Braket's REST JSON protocol.
export const isoTime = value => {
  const at = new Date(value);
  return value && !Number.isNaN(at.getTime()) ? at.toISOString() : '';
};

export function deviceSummary(device) {
  let capabilities = {};
  try { capabilities = JSON.parse(device.deviceCapabilities || '{}'); } catch { capabilities = {}; }
  const action = capabilities.action?.['braket.ir.openqasm.program'] || {};
  return {
    name: device.deviceName || '', provider: device.providerName || '', status: device.deviceStatus || '',
    qubits: capabilities.paradigm?.qubitCount ?? '', shots: (capabilities.service?.shotsRange || []).join(' - '),
    gates: (action.supportedOperations || []).join(', '),
  };
}

export function taskRows(tasks) {
  return (tasks || []).map(task => ({
    arn: task.quantumTaskArn || '',
    id: String(task.quantumTaskArn || '').split('/').pop(),
    status: task.status || '', shots: task.shots ?? '',
    results: task.outputS3Bucket ? 's3://' + task.outputS3Bucket + '/' + (task.outputS3Directory || '') + '/results.json' : '',
    created: isoTime(task.createdAt),
  }));
}
