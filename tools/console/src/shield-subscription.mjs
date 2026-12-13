// Requests and response checks of the AWS Shield panel. The panel sends the
// same json-1.1 operations an SDK sends and shows only what they return.

export const shieldTarget = 'AWSShield_20160616';
export const shieldPageLimit = 50;

export function shieldRequest(operation, region, input = {}) {
  return {path: '/', options: {method: 'POST', headers: {
    'Content-Type': 'application/x-amz-json-1.1', 'X-Amz-Target': shieldTarget + '.' + operation,
    'X-Simulator-Service': 'shield', 'X-Simulator-Region': region}, body: JSON.stringify(input)}};
}

// shieldCall sends one operation and returns its parsed output.
export async function shieldCall(request, region, operation, input, signal) {
  const {path, options} = shieldRequest(operation, region, input);
  const response = await request(path, {...options, signal});
  const text = await response.text();
  return text ? JSON.parse(text) : {};
}

// shieldAll follows NextToken until the service stops sending one. A list that
// still has a token after shieldPageLimit pages is reported as truncated
// instead of being shown as complete.
export async function shieldAll(request, region, operation, member, input, signal) {
  const items = [];
  let token = '';
  for (let page = 0; page < shieldPageLimit; page += 1) {
    const output = await shieldCall(request, region, operation, token ? {...input, NextToken: token} : input, signal);
    if (!Array.isArray(output?.[member])) throw Error('Invalid AWS Shield ' + operation + ' response.');
    items.push(...output[member]);
    token = output.NextToken || '';
    if (!token) return {items, truncated: false};
  }
  return {items, truncated: true};
}

const day = 24 * 60 * 60;

// subscriptionFacts checks a DescribeSubscription output and projects what the
// panel shows. Times are epoch seconds on the wire.
export function subscriptionFacts(output) {
  const sub = output?.Subscription;
  if (!sub || !Number.isFinite(sub.StartTime) || !Number.isFinite(sub.EndTime) || typeof sub.AutoRenew !== 'string' ||
      typeof sub.SubscriptionArn !== 'string' || !Array.isArray(sub.Limits))
    throw Error('Invalid AWS Shield subscription response.');
  return {
    arn: sub.SubscriptionArn, autoRenew: sub.AutoRenew, proactive: sub.ProactiveEngagementStatus || '',
    start: new Date(sub.StartTime * 1000).toISOString(), end: new Date(sub.EndTime * 1000).toISOString(),
    termDays: Math.round((sub.EndTime - sub.StartTime) / day),
    limits: sub.Limits.map(limit => ({type: limit.Type, max: limit.Max})),
  };
}

export function protectionRows(items) {
  return items.map(item => {
    if (typeof item?.Id !== 'string' || typeof item.ResourceArn !== 'string') throw Error('Invalid AWS Shield protection.');
    return {id: item.Id, name: item.Name || '', resource: item.ResourceArn, type: resourceType(item.ResourceArn)};
  });
}

export function groupRows(items) {
  return items.map(item => {
    if (typeof item?.ProtectionGroupId !== 'string' || typeof item.Pattern !== 'string') throw Error('Invalid AWS Shield protection group.');
    return {id: item.ProtectionGroupId, pattern: item.Pattern, aggregation: item.Aggregation || '',
      resourceType: item.ResourceType || '', members: Array.isArray(item.Members) ? item.Members.length : 0};
  });
}

function resourceType(arn) {
  if (arn.includes(':distribution/')) return 'CloudFront distribution';
  if (arn.includes(':hostedzone/')) return 'Route 53 hosted zone';
  if (arn.includes(':accelerator/')) return 'Global Accelerator accelerator';
  if (arn.includes(':eip-allocation/')) return 'Elastic IP allocation';
  return 'Load balancer';
}

// attackFacts reports the attack count of a DescribeAttackStatistics output.
export function attackFacts(output) {
  const items = output?.DataItems;
  if (!Array.isArray(items) || !output.TimeRange) throw Error('Invalid AWS Shield attack statistics response.');
  return {
    from: new Date(output.TimeRange.FromInclusive * 1000).toISOString().slice(0, 10),
    to: new Date(output.TimeRange.ToExclusive * 1000).toISOString().slice(0, 10),
    count: items.reduce((sum, item) => sum + (Number(item.AttackCount) || 0), 0),
  };
}
