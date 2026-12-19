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

// Operations the invitations panel needs.
export const invitationOperations = ['ListInvitations', 'RejectInvitation', 'CreateMember'];

// Parses a comma or space separated list of 12-digit AWS account IDs for an
// invitation proposal. Anything else is refused before a request is sent.
export function inviteActions(text) {
  const accounts = String(text).split(/[\s,]+/).filter(Boolean);
  if (!accounts.length) throw new Error('Enter at least one 12-digit AWS account ID.');
  for (const account of accounts) {
    if (!/^[0-9]{12}$/.test(account)) throw new Error(account + ' is not a 12-digit AWS account ID.');
  }
  return {Invitations: accounts.map(Principal => ({Principal}))};
}

export function proposalBody(form) {
  const body = {ClientRequestToken: form.token, MemberId: form.member, Actions: form.actions};
  if (form.description) body.Description = form.description;
  return body;
}

export function voteBody(member, vote) {
  return {VoterMemberId: member, Vote: vote};
}

export function memberBody(form) {
  return {
    ClientRequestToken: form.token, InvitationId: form.invitation,
    MemberConfiguration: {Name: form.name.trim(), FrameworkConfiguration: {Fabric: {AdminUsername: form.username, AdminPassword: form.password}}}
  };
}

// Reads every page of a list, following each NextToken.
export async function collect(request, region, path, member, extra, signal) {
  const all = []; let cursor = '';
  do {
    const result = await fetchPage(request, region, path, member, cursor, extra, signal);
    all.push(...result.items); cursor = result.next;
  } while (cursor);
  return all;
}
