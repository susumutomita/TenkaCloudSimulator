export const caseOperations = ['GetCase', 'UpdateCase', 'UpdateCaseStatus', 'CloseCase'];

// The self-managed transitions documented for UpdateCaseStatus. Closing is a separate operation.
const transitions = {
  'Submitted': ['Detection and Analysis', 'Containment, Eradication and Recovery', 'Post-incident Activities'],
  'Detection and Analysis': ['Containment, Eradication and Recovery', 'Post-incident Activities'],
  'Containment, Eradication and Recovery': ['Detection and Analysis', 'Post-incident Activities'],
  'Post-incident Activities': ['Containment, Eradication and Recovery', 'Detection and Analysis'],
};

export function nextStatuses(status) {
  return transitions[status] ? [...transitions[status]] : [];
}

const emailPattern = /^[a-zA-Z0-9.!#$%&'*+/=?^_`{|}~-]+@[a-zA-Z0-9-]+(?:\.[a-zA-Z0-9-]+)*$/;

// Returns an error message, or '' when the address can be added as a watcher.
export function watcherProblem(email, watchers) {
  if (typeof email !== 'string' || email.length < 6 || email.length > 254 || !emailPattern.test(email)) return 'invalid';
  if ((watchers || []).some(w => w.email.toLowerCase() === email.toLowerCase())) return 'duplicate';
  if ((watchers || []).length >= 30) return 'full';
  return '';
}

const routes = {
  GetCase: ['GET', 'get-case'], UpdateCase: ['POST', 'update-case'],
  UpdateCaseStatus: ['POST', 'update-case-status'], CloseCase: ['POST', 'close-case'],
};

export async function securityIRCase(request, region, operation, caseId, input, signal) {
  const route = routes[operation];
  if (!route || !/^\d{10}$/.test(caseId)) throw Error('Unknown Security Incident Response case operation.');
  const init = {method: route[0], signal, redirect: 'error',
    headers: {'X-Simulator-Service': 'security-ir', 'X-Simulator-Region': region}};
  if (route[0] === 'POST') {
    init.headers['Content-Type'] = 'application/json';
    init.body = JSON.stringify(input || {});
  }
  const response = await request('/v1/cases/' + caseId + '/' + route[1], init);
  const text = await response.text();
  const output = text ? JSON.parse(text) : {};
  if (!response.ok) throw Error(output.message || output.__type || String(response.status));
  if (operation === 'GetCase' && output.caseArn?.split('/').pop() !== caseId) throw Error('Invalid case response.');
  return output;
}
