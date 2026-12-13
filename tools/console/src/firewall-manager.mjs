// Requests and response checks of the AWS Firewall Manager panel. The panel
// sends the same json-1.1 operations an SDK sends and shows only what they
// return.

export const fmsTarget = 'AWSFMS_20180101';
export const fmsPageLimit = 50;
export const fmsResourceTypes = ['AWS::ElasticLoadBalancingV2::LoadBalancer', 'AWS::CloudFront::Distribution'];

export function fmsRequest(operation, region, input = {}) {
  return {path: '/', options: {method: 'POST', headers: {
    'Content-Type': 'application/x-amz-json-1.1', 'X-Amz-Target': fmsTarget + '.' + operation,
    'X-Simulator-Service': 'fms', 'X-Simulator-Region': region}, body: JSON.stringify(input)}};
}

// fmsCall sends one operation and returns its parsed output. An operation
// without output answers with an empty object or an empty body.
export async function fmsCall(request, region, operation, input, signal) {
  const {path, options} = fmsRequest(operation, region, input);
  const response = await request(path, {...options, signal});
  const text = await response.text();
  return text ? JSON.parse(text) : {};
}

// fmsAll follows NextToken until the service stops sending one. A list that
// still has a token after fmsPageLimit pages is reported as truncated instead
// of being shown as complete.
export async function fmsAll(request, region, operation, member, input, signal) {
  const items = [];
  let token = '';
  for (let page = 0; page < fmsPageLimit; page += 1) {
    const output = await fmsCall(request, region, operation, token ? {...input, NextToken: token} : input, signal);
    if (!Array.isArray(output?.[member])) throw Error('Invalid AWS Firewall Manager ' + operation + ' response.');
    items.push(...output[member]);
    token = output.NextToken || '';
    if (!token) return {items, truncated: false};
  }
  return {items, truncated: true};
}

// loadAdministrator returns the default administrator, or null when the
// service reports that none is set. Every other failure is thrown.
export async function loadAdministrator(request, region, signal) {
  let output;
  try {
    output = await fmsCall(request, region, 'GetAdminAccount', {}, signal);
  } catch (cause) {
    if (cause?.code === 'ResourceNotFoundException') return null;
    throw cause;
  }
  if (typeof output?.AdminAccount !== 'string' || typeof output.RoleStatus !== 'string')
    throw Error('Invalid AWS Firewall Manager GetAdminAccount response.');
  return {account: output.AdminAccount, status: output.RoleStatus};
}

export function policyRows(items) {
  return items.map(item => {
    if (typeof item?.PolicyId !== 'string' || typeof item.PolicyName !== 'string' || typeof item.RemediationEnabled !== 'boolean')
      throw Error('Invalid AWS Firewall Manager policy summary.');
    return {id: item.PolicyId, name: item.PolicyName, type: item.SecurityServiceType || '', resourceType: item.ResourceType || '',
      remediation: item.RemediationEnabled, status: item.PolicyStatus || ''};
  });
}

// newPolicy builds the Policy member of a PutPolicy request that creates a
// Shield Advanced policy.
export function newPolicy(name, resourceType, remediation) {
  const trimmed = String(name || '').trim();
  if (!trimmed) throw Error('Enter a policy name.');
  if (!fmsResourceTypes.includes(resourceType)) throw Error('Choose a resource type.');
  return {PolicyName: trimmed, SecurityServicePolicyData: {Type: 'SHIELD_ADVANCED'}, ResourceType: resourceType,
    ExcludeResourceTags: false, RemediationEnabled: !!remediation};
}

// loadPolicyDetail reads one policy and its compliance. The compliance detail
// exists only while the account is in the scope of the policy, which the
// status list shows.
export async function loadPolicyDetail(request, region, id, account, signal) {
  const got = await fmsCall(request, region, 'GetPolicy', {PolicyId: id}, signal);
  if (got?.Policy?.PolicyId !== id || typeof got.Policy.PolicyUpdateToken !== 'string')
    throw Error('Invalid AWS Firewall Manager GetPolicy response.');
  const statuses = await fmsAll(request, region, 'ListComplianceStatus', 'PolicyComplianceStatusList', {PolicyId: id}, signal);
  const own = statuses.items.find(item => item?.MemberAccount === account);
  if (!own) return {policy: got.Policy, inScope: false, violators: [], issues: []};
  const result = own.EvaluationResults?.[0];
  if (typeof result?.ComplianceStatus !== 'string' || !Number.isFinite(result.ViolatorCount))
    throw Error('Invalid AWS Firewall Manager compliance status.');
  const detail = (await fmsCall(request, region, 'GetComplianceDetail', {PolicyId: id, MemberAccount: account}, signal)).PolicyComplianceDetail;
  if (!Array.isArray(detail?.Violators)) throw Error('Invalid AWS Firewall Manager GetComplianceDetail response.');
  return {
    policy: got.Policy, inScope: true, compliance: result.ComplianceStatus, violatorCount: result.ViolatorCount,
    limitExceeded: !!detail.EvaluationLimitExceeded,
    updated: Number.isFinite(own.LastUpdated) ? new Date(own.LastUpdated * 1000).toISOString() : '',
    issues: Object.entries(detail.IssueInfoMap || {}).map(([service, message]) => ({service, message})),
    violators: detail.Violators.map(item => {
      if (typeof item?.ResourceId !== 'string') throw Error('Invalid AWS Firewall Manager violator.');
      return {id: item.ResourceId, type: item.ResourceType || '', reason: item.ViolationReason || ''};
    }),
  };
}

// createSelector runs one detail load per selected policy. Selecting again
// aborts the load of the previous selection and clears its detail at once, and
// a result or failure that arrives for a selection that is no longer current
// is dropped, so the view never shows one policy's data under another.
export function createSelector(load, show) {
  let controller = null, selected = '';
  return {
    select(id) {
      controller?.abort();
      controller = null;
      selected = id || '';
      show({id: selected, detail: null, error: '', loading: !!selected});
      if (!selected) return Promise.resolve();
      const mine = controller = new AbortController();
      const current = () => !mine.signal.aborted && selected === id;
      return load(id, mine.signal).then(
        detail => { if (current()) show({id, detail, error: '', loading: false}); },
        cause => { if (current()) show({id, detail: null, error: cause.message, loading: false}); });
    },
    stop() { controller?.abort(); },
  };
}

// writablePolicy returns the loaded policy of the selected ID for a write, or
// null while the view still holds no detail of exactly that selection.
export function writablePolicy(view) {
  const policy = view?.detail?.policy;
  return view?.id && policy?.PolicyId === view.id ? policy : null;
}
