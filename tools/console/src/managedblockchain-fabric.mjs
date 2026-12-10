// Pure helpers of the Managed Blockchain Fabric panel. They talk to the actual
// control plane through the console's request function and invent no data.
export const fabricOperations = ['CreateNetwork', 'ListNetworks', 'GetNetwork', 'ListMembers', 'DeleteMember', 'CreateNode', 'ListNodes', 'DeleteNode'];
export const editions = Object.freeze(['STARTER', 'STANDARD']);
export const instanceTypes = Object.freeze({STARTER: ['bc.t3.small', 'bc.t3.medium'], STANDARD: ['bc.t3.large', 'bc.m5.large', 'bc.c5.large']});

export function headers(region) {
  return {'Content-Type': 'application/json', 'X-Simulator-Service': 'managedblockchain', 'X-Simulator-Region': region};
}

// A response body may be empty (a delete answers with no members).
export function parseBody(text) { return text ? JSON.parse(text) : {}; }

export function listPath(base, nextToken, extra = {}) {
  const query = new URLSearchParams(extra);
  if (nextToken) query.set('nextToken', nextToken);
  const text = query.toString();
  return text ? base + '?' + text : base;
}

// Reads one page of a list. The next page is requested with the NextToken the
// service returned for this page; the first page is requested without one.
export async function fetchPage(request, region, base, member, nextToken, extra, signal) {
  const response = await request(listPath(base, nextToken, extra), {method: 'GET', headers: headers(region), signal});
  const body = parseBody(await response.text());
  if (!response.ok) throw new Error(body.message || body.Message || 'HTTP ' + response.status);
  return {items: Array.isArray(body[member]) ? body[member] : [], next: typeof body.NextToken === 'string' ? body.NextToken : ''};
}

// Page bookkeeping: tokens[i] is the token that fetches page i (page 0 has none).
export function nextPage(tokens, index, next) {
  const result = tokens.slice(0, index + 1);
  if (next) result[index + 1] = next;
  return result;
}

export function networkBody(form) {
  return {
    ClientRequestToken: form.token, Name: form.name.trim(), Framework: 'HYPERLEDGER_FABRIC', FrameworkVersion: form.version,
    FrameworkConfiguration: {Fabric: {Edition: form.edition}},
    VotingPolicy: {ApprovalThresholdPolicy: {ThresholdPercentage: 50, ProposalDurationInHours: 24, ThresholdComparator: 'GREATER_THAN'}},
    MemberConfiguration: {Name: form.member.trim(), FrameworkConfiguration: {Fabric: {AdminUsername: form.username, AdminPassword: form.password}}}
  };
}

export function nodeBody(form) {
  return {ClientRequestToken: form.token, MemberId: form.member, NodeConfiguration: {InstanceType: form.instanceType}};
}

export async function send(request, region, path, method, body, signal) {
  const response = await request(path, {method, headers: headers(region), signal, body: body === undefined ? undefined : JSON.stringify(body)});
  const parsed = parseBody(await response.text());
  if (!response.ok) throw new Error(parsed.message || parsed.Message || 'HTTP ' + response.status);
  return parsed;
}
