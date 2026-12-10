// Pure helpers for the Amazon MQ panel. The panel reads the same HTTP API as SDKs and Scalar.

/** Parse a response body; a 204 or other empty body is an empty object, never an error. */
export function parseBody(text) {
  if (!text || !text.trim()) return {};
  const value = JSON.parse(text);
  if (value === null || typeof value !== 'object' || Array.isArray(value)) throw Error('Unexpected Amazon MQ response.');
  return value;
}

/** Error text of an Amazon MQ failure; the service sends Message or message. */
export function errorText(status, body) {
  return body.Message || body.message || 'HTTP ' + status;
}

/** Only a RUNNING broker accepts a reboot or deletion; every other state answers a refusal. */
export function canChange(state) {
  return state === 'RUNNING';
}

export function stateType(state) {
  if (state === 'RUNNING') return 'success';
  if (state === 'CREATION_FAILED' || state === 'CRITICAL_ACTION_REQUIRED') return 'error';
  return state ? 'in-progress' : 'pending';
}

/** Rows of the broker table from a ListBrokers page, newest page appended. */
export function brokerRows(pages) {
  return pages.flatMap(page => Array.isArray(page.brokerSummaries) ? page.brokerSummaries : []).map(b => ({
    id: b.brokerId, name: b.brokerName, state: b.brokerState, engine: b.engineType,
    mode: b.deploymentMode, instance: b.hostInstanceType
  }));
}

export function pendingSummary(broker) {
  const parts = [];
  if (broker.pendingEngineVersion) parts.push('engine ' + broker.pendingEngineVersion);
  if (broker.pendingHostInstanceType) parts.push('instance ' + broker.pendingHostInstanceType);
  if (Array.isArray(broker.pendingSecurityGroups)) parts.push('security groups ' + broker.pendingSecurityGroups.join(','));
  if (broker.configurations?.pending) parts.push('configuration revision ' + broker.configurations.pending.revision);
  return parts.join('; ');
}
