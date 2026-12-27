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

/** UpdateBroker, RebootBroker and DeleteBroker all require RUNNING. */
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
    id: b.brokerId, arn: b.brokerArn, name: b.brokerName, state: b.brokerState, engine: b.engineType,
    mode: b.deploymentMode, instance: b.hostInstanceType
  }));
}

export function pendingSummary(broker, t = en => en) {
  const parts = [];
  if (broker.pendingEngineVersion) parts.push(t('engine ', 'エンジン ') + broker.pendingEngineVersion);
  if (broker.pendingHostInstanceType) parts.push(t('instance ', 'インスタンス ') + broker.pendingHostInstanceType);
  if (Array.isArray(broker.pendingSecurityGroups)) parts.push(t('security groups ', 'セキュリティグループ ') + broker.pendingSecurityGroups.join(','));
  if (broker.configurations?.pending) parts.push(t('configuration revision ', '設定リビジョン ') + broker.configurations.pending.revision);
  return parts.join(t('; ', '、'));
}

// Match mqVersion and mqUpgradeRule, including the uint64 bounds. A series
// omits the patch, so only compare the parts specified by both versions.
function version(value) {
  if (typeof value !== 'string' || value.length > 32) return null;
  const parts = value.split('.');
  if (parts.length < 2 || parts.length > 3 || parts.some(p => !/^(0|[1-9][0-9]*)$/.test(p))) return null;
  const numbers = parts.map(BigInt);
  return numbers.some(n => n > 18446744073709551615n) ? null : numbers;
}

function lower(left, right) {
  for (let i = 0; i < Math.min(left.length, right.length); i++) {
    if (left[i] !== right[i]) return left[i] < right[i];
  }
  return false;
}

// Omitting engineVersion preserves any pending upgrade. Sending the current
// version unnecessarily would itself create a pending change.
export function brokerUpdate(broker, target, automatic) {
  const input = {};
  const value = target.trim();
  if (value && value !== (broker.pendingEngineVersion || broker.engineVersion)) input.engineVersion = value;
  if (automatic !== broker.autoMinorVersionUpgrade) input.autoMinorVersionUpgrade = automatic;
  if (!Object.keys(input).length) return {problem: 'unchanged'};
  const running = version(broker.engineVersion);
  const pending = input.engineVersion || broker.pendingEngineVersion;
  const next = version(pending);
  if (pending ? !next : broker.engineVersion && !running) return {problem: 'version'};
  if (running && next && lower(next, running)) return {problem: 'downgrade'};
  if (!automatic) {
    const threshold = broker.engineType === 'ACTIVEMQ' ? [5n, 18n] : [3n, 13n];
    if (!running || !lower(running, threshold) || (next && !lower(next, threshold))) return {problem: 'automatic'};
  }
  return {input};
}
