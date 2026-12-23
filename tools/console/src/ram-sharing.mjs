// Pure helpers of the AWS Resource Access Manager sharing panel.
export const ramOperations = {
  GetResourceShareAssociations: 'resourceShareAssociations',
  GetResourceShareInvitations: 'resourceShareInvitations',
  AssociateResourceShare: 'resourceShareAssociations',
  DisassociateResourceShare: 'resourceShareAssociations',
  AcceptResourceShareInvitation: 'resourceShareInvitation',
  RejectResourceShareInvitation: 'resourceShareInvitation',
};

// The simulator accepts only 12-digit account IDs as principals.
export const validPrincipal = text => /^[0-9]{12}$/.test(text);

// The simulator decides whether the ARN names a resource that can be shared.
export const validResource = text => /^arn:[^:\s]+:[^:\s]+:[^:\s]+:[0-9]{12}:\S+$/.test(text);

export const pageSize = 20;

// The first page carries no token; the token a page returns is stored at the
// index of the page it opens.
export function pageInput(base, tokens, index) {
  const input = {...base, maxResults: pageSize};
  if (index > 0) {
    if (typeof tokens[index] !== 'string' || !tokens[index]) throw Error('The page token is missing.');
    input.nextToken = tokens[index];
  }
  return input;
}

export function recordToken(tokens, index, next) {
  const copy = tokens.slice(0, index + 1);
  if (next === undefined || next === null) return copy;
  if (typeof next !== 'string' || !next) throw Error('Invalid RAM page token.');
  copy[index + 1] = next;
  return copy;
}

export async function ramCall(request, region, operation, input, signal) {
  const member = ramOperations[operation];
  if (!member) throw Error('Unknown RAM operation.');
  const response = await request('/' + operation.toLowerCase(), {
    method: 'POST', signal, redirect: 'error',
    headers: {'Content-Type': 'application/json', 'X-Simulator-Service': 'ram', 'X-Simulator-Region': region},
    body: JSON.stringify(input),
  });
  const text = await response.text();
  const output = text ? JSON.parse(text) : {};
  if (!response.ok) throw Error(output.message || output.__type || 'HTTP ' + response.status);
  if (output[member] === undefined) throw Error('Invalid RAM response.');
  return output;
}

// Epoch seconds on the wire; an empty cell when absent.
export const when = value => typeof value === 'number' ? new Date(value * 1000).toISOString() : '';

// Loads one page for one table. The failure belongs to that table only, so a
// failed read can never be cleared by the success of another table's read.
export async function loadPage(request, region, operation, base, tokens, index, signal) {
  try {
    const output = await ramCall(request, region, operation, pageInput(base, tokens, index), signal);
    return {rows: output[ramOperations[operation]], tokens: recordToken(tokens, index, output.nextToken), error: ''};
  } catch (error) {
    if (signal?.aborted) return null;
    return {rows: [], tokens: tokens.slice(0, index + 1), error: error.message};
  }
}
