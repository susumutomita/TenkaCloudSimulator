// Native AWS Signer calls for the jobs of one Notation signing profile. Every
// value shown comes from a response of the simulator's own REST API and is
// checked against the profile it was asked for before it is displayed.
export const signerJobOperations = ['SignPayload', 'ListSigningJobs', 'DescribeSigningJob', 'RevokeSignature', 'RevokeSigningProfile'];

const profileName = /^[a-zA-Z0-9_]{2,64}$/;
const version = /^[a-zA-Z0-9]{10}$/;
const jobId = /^[A-Za-z0-9-]{1,128}$/;
const notation = 'Notation-OCI-SHA384-ECDSA';
export const payloadFormat = 'application/vnd.cncf.notary.payload.v1+json';
// A payload is 1 to 4096 bytes; the listing holds at most 1000 jobs of 25 per page.
export const maxPayloadBytes = 4096;
const maxPages = 40;

// The Notation profile of a GetSigningProfile detail row, or null when the row
// is not a profile of the selected Region that this panel can sign with.
export function signerProfile(service, resource, detail, region) {
  if (service?.model !== 'signer' || resource?.kind !== 'signingProfile' ||
      !signerJobOperations.every(operation => service.operations?.includes(operation))) return null;
  const name = detail?.profileName, arn = detail?.arn;
  if (typeof name !== 'string' || !profileName.test(name) || typeof arn !== 'string' || detail.platformId !== notation ||
      typeof detail.profileVersion !== 'string' || !version.test(detail.profileVersion) ||
      !['Active', 'Canceled', 'Revoked'].includes(detail.status)) return null;
  const parts = arn.split(':');
  if (parts.length !== 6 || parts[0] !== 'arn' || parts[2] !== 'signer' || parts[3] !== region ||
      !/^[0-9]{12}$/.test(parts[4]) || parts[5] !== '/signing-profiles/' + name) return null;
  return {name, arn, version: detail.profileVersion, status: detail.status};
}

// UTF-8 text to the base64 of the payload member, or an error the form can show.
export function encodePayload(text) {
  const bytes = new TextEncoder().encode(text);
  if (bytes.length < 1 || bytes.length > maxPayloadBytes) throw Error('The payload must be 1 to 4096 bytes.');
  let binary = '';
  for (const byte of bytes) binary += String.fromCharCode(byte);
  return btoa(binary);
}

async function send(request, region, method, path, body, signal) {
  const options = {method, signal, redirect: 'error',
    headers: {'X-Simulator-Service': 'signer', 'X-Simulator-Region': region}};
  if (body !== undefined) {
    options.headers['Content-Type'] = 'application/json';
    options.body = JSON.stringify(body);
  }
  return request(path, options);
}

// Reads a body that may legitimately be empty: a 204 or an empty 200 is {}.
async function readBody(response) {
  const text = await response.text();
  if (!text) return {};
  let value;
  try { value = JSON.parse(text); } catch { throw Error('Signer returned a body that is not JSON.'); }
  if (!value || typeof value !== 'object' || Array.isArray(value)) throw Error('Signer returned an unexpected body.');
  return value;
}

export function jobRow(row, profile) {
  if (!row || typeof row !== 'object' || typeof row.jobId !== 'string' || !jobId.test(row.jobId) ||
      row.profileName !== profile.name || row.status !== 'Succeeded' || typeof row.isRevoked !== 'boolean' ||
      typeof row.createdAt !== 'number' || typeof row.signatureExpiresAt !== 'number')
    throw Error('Invalid Signer job summary.');
  return {id: row.jobId, created: new Date(row.createdAt * 1000).toISOString(),
    expires: new Date(row.signatureExpiresAt * 1000).toISOString(), revoked: row.isRevoked};
}

// Lists every job of the Region and keeps those of this profile, following each token once.
export async function listJobs(request, region, profile, signal) {
  const rows = [], seen = new Set(), tokens = new Set();
  let token = '';
  for (let page = 0; ; page++) {
    if (page === maxPages) throw Error('Signer returned more job pages than a Region can hold.');
    const query = '?maxResults=25' + (token ? '&nextToken=' + encodeURIComponent(token) : '');
    const output = await readBody(await send(request, region, 'GET', '/signing-jobs' + query, undefined, signal));
    if (!Array.isArray(output.jobs)) throw Error('Invalid Signer job list.');
    for (const item of output.jobs) {
      if (item?.profileName !== profile.name) continue;
      const row = jobRow(item, profile);
      if (seen.has(row.id)) throw Error('Signer listed a job twice.');
      seen.add(row.id);
      rows.push(row);
    }
    token = output.nextToken;
    if (token === undefined || token === null) return rows;
    if (typeof token !== 'string' || !token || tokens.has(token) || !output.jobs.length) throw Error('Invalid Signer job list token.');
    tokens.add(token);
  }
}

export async function signPayload(request, region, profile, text, signal) {
  const payload = encodePayload(text);
  const output = await readBody(await send(request, region, 'POST', '/signing-jobs/with-payload',
    {profileName: profile.name, payload, payloadFormat}, signal));
  if (typeof output.jobId !== 'string' || !jobId.test(output.jobId) || typeof output.signature !== 'string' || !output.signature)
    throw Error('Signer did not return a job and a signature.');
  return {id: output.jobId, signature: output.signature};
}

export async function revokeJob(request, region, id, reason, signal) {
  if (!jobId.test(id) || reason.length < 1 || reason.length > 500) throw Error('A reason of 1 to 500 characters is required.');
  await readBody(await send(request, region, 'PUT', '/signing-jobs/' + id + '/revoke', {reason}, signal));
}

export async function revokeProfile(request, region, profile, reason, effectiveSeconds, signal) {
  if (reason.length < 1 || reason.length > 500 || !Number.isSafeInteger(effectiveSeconds) || effectiveSeconds < 0)
    throw Error('A reason of 1 to 500 characters and an effective time are required.');
  await readBody(await send(request, region, 'PUT', '/signing-profiles/' + profile.name + '/revoke',
    {profileVersion: profile.version, reason, effectiveTime: effectiveSeconds}, signal));
}
