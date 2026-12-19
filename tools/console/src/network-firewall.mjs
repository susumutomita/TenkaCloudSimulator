// Pure helpers of the AWS Network Firewall firewalls panel. The panel sends
// the same JSON 1.0 operations an SDK sends and shows only what they return.

export const nfTarget = 'NetworkFirewall_20201112';
export const nfPageLimit = 50;
export const nfOperations = ['ListFirewalls', 'DescribeFirewall', 'CreateFirewall', 'DeleteFirewall',
  'UpdateFirewallDeleteProtection', 'ListFirewallPolicies'];

export function nfRequest(operation, region, input = {}) {
  return {path: '/', options: {method: 'POST', redirect: 'error', headers: {
    'Content-Type': 'application/x-amz-json-1.0', 'X-Amz-Target': nfTarget + '.' + operation,
    'X-Simulator-Service': 'network-firewall', 'X-Simulator-Region': region}, body: JSON.stringify(input)}};
}

// nfCall sends one operation and returns its parsed output. An empty body is
// an empty output; an error response is thrown with the service's message.
export async function nfCall(request, region, operation, input, signal) {
  const {path, options} = nfRequest(operation, region, input);
  const response = await request(path, {...options, signal});
  const text = await response.text();
  const output = text ? JSON.parse(text) : {};
  if (!response.ok) throw Error(output.message || output.Message || output.__type || 'HTTP ' + response.status);
  return output;
}

// nfAll follows NextToken until the service stops sending one. The first page
// carries no token; a list that still has a token after nfPageLimit pages is
// reported as truncated.
export async function nfAll(request, region, operation, member, input, signal) {
  const items = [];
  let token = '';
  for (let page = 0; page < nfPageLimit; page += 1) {
    const output = await nfCall(request, region, operation, token ? {...input, NextToken: token} : input, signal);
    if (!Array.isArray(output?.[member])) throw Error('Invalid AWS Network Firewall ' + operation + ' response.');
    items.push(...output[member]);
    token = output.NextToken || '';
    if (!token) return {items, truncated: false};
  }
  return {items, truncated: true};
}

export function firewallRows(items) {
  return items.map(item => {
    if (typeof item?.FirewallArn !== 'string') throw Error('Invalid firewall.');
    return {arn: item.FirewallArn, name: item.FirewallName || ''};
  });
}

export function policyRows(items) {
  return items.map(item => {
    if (typeof item?.Arn !== 'string') throw Error('Invalid firewall policy.');
    return {arn: item.Arn, name: item.Name || ''};
  });
}

// firewallDetail reads a DescribeFirewall output.
export function firewallDetail(output) {
  const firewall = output?.Firewall;
  if (typeof firewall?.FirewallArn !== 'string' || !Array.isArray(firewall.SubnetMappings)) throw Error('Invalid DescribeFirewall response.');
  return {arn: firewall.FirewallArn, name: firewall.FirewallName || '', policy: firewall.FirewallPolicyArn || '', vpc: firewall.VpcId || '',
    subnets: firewall.SubnetMappings.map(m => m.SubnetId), description: firewall.Description || '',
    deleteProtection: firewall.DeleteProtection === true, subnetProtection: firewall.SubnetChangeProtection === true,
    policyProtection: firewall.FirewallPolicyChangeProtection === true,
    status: output.FirewallStatus?.Status || '', sync: output.FirewallStatus?.ConfigurationSyncStateSummary || '',
    token: output.UpdateToken || ''};
}

// subnetMappings parses subnet IDs separated by commas or white space.
export function subnetMappings(text) {
  const ids = String(text || '').split(/[\s,]+/).filter(Boolean);
  if (ids.length === 0) throw Error('Enter at least one subnet ID.');
  if (new Set(ids).size !== ids.length) throw Error('A subnet is listed twice.');
  return ids.map(id => ({SubnetId: id}));
}

// detailLoader loads the detail of one selected firewall at a time. Selecting
// another firewall aborts the previous load, and a response that arrives for
// a firewall that is no longer selected is dropped.
export function detailLoader(request, region, {publish, report}) {
  let current = null;
  return {
    load(arn) {
      current?.controller.abort();
      const controller = new AbortController();
      const mine = {arn, controller};
      current = mine;
      publish(null);
      report('');
      if (!arn) return Promise.resolve();
      return nfCall(request, region, 'DescribeFirewall', {FirewallArn: arn}, controller.signal)
        .then(output => { if (current === mine) publish(firewallDetail(output)); })
        .catch(cause => { if (current === mine && !controller.signal.aborted) report(cause.message); });
    },
    selected: () => current?.arn || '',
    stop() { current?.controller.abort(); current = null; },
  };
}
