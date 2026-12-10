// Pure helpers for the Amazon GuardDuty findings and members panel.

// The finding types CreateSampleFindings serves in the simulator.
export const GUARDDUTY_SAMPLE_TYPES = [
  'Policy:IAMUser/RootCredentialUsage',
  'Policy:S3/BucketAnonymousAccessGranted',
  'Policy:S3/BucketBlockPublicAccessDisabled',
  'Policy:S3/BucketPublicAccessGranted',
  'Stealth:IAMUser/CloudTrailLoggingDisabled',
  'Stealth:S3/ServerAccessLoggingDisabled',
  'UnauthorizedAccess:IAMUser/ConsoleLoginSuccess.B'
];

// ListFindings and ListMembers return at most 50 items per page.
export const GUARDDUTY_PAGE_SIZE = 50;

// Documented severity ranges: Low 1.0-3.9, Medium 4.0-6.9, High 7.0-8.9, Critical 9.0-10.0.
export function severityLevel(value) {
  if (typeof value !== 'number' || !Number.isFinite(value)) return '';
  if (value >= 9) return 'Critical';
  if (value >= 7) return 'High';
  if (value >= 4) return 'Medium';
  return 'Low';
}

export function parseBody(text) {
  return text ? JSON.parse(text) : {};
}

export function errorMessage(body, status) {
  const message = body?.message ?? body?.Message;
  return typeof message === 'string' && message ? message : 'HTTP ' + status;
}

export function detectorPath(id, suffix = '') {
  if (typeof id !== 'string' || !/^[0-9a-f]{32}$/.test(id)) throw new Error('A detector ID is 32 lowercase hexadecimal characters.');
  return '/detector/' + id + suffix;
}

// archived is 'all', 'true' or 'false' (the service.archived criterion).
export function listFindingsBody(archived, token) {
  const body = {maxResults: GUARDDUTY_PAGE_SIZE, sortCriteria: {attributeName: 'updatedAt', orderBy: 'DESC'}};
  if (archived === 'true' || archived === 'false') body.findingCriteria = {criterion: {'service.archived': {eq: [archived]}}};
  if (token) body.nextToken = token;
  return body;
}

export function membersQuery(token) {
  const query = new URLSearchParams({onlyAssociated: 'false', maxResults: String(GUARDDUTY_PAGE_SIZE)});
  if (token) query.set('nextToken', token);
  return '?' + query.toString();
}

// Page tokens: the first page has none; the token a page returns opens the next one.
export function pageTokens(tokens, index, next) {
  const kept = tokens.slice(0, index + 1);
  return typeof next === 'string' && next ? [...kept, next] : kept;
}

export function findingRow(finding) {
  const service = finding?.service || {};
  return {
    id: finding?.id ?? '',
    type: finding?.type ?? '',
    severity: typeof finding?.severity === 'number' ? finding.severity : null,
    level: severityLevel(finding?.severity),
    resourceType: finding?.resource?.resourceType ?? '',
    archived: service.archived === true,
    feedback: service.userFeedback ?? '',
    sample: service.additionalInfo?.value === '{"sample":true}',
    createdAt: finding?.createdAt ?? '',
    updatedAt: finding?.updatedAt ?? ''
  };
}

// GetFindings may return findings in any order: keep the order of the listed IDs.
export function findingRows(ids, body) {
  const byId = new Map((Array.isArray(body?.findings) ? body.findings : []).map(f => [f.id, findingRow(f)]));
  return (Array.isArray(ids) ? ids : []).filter(id => byId.has(id)).map(id => byId.get(id));
}

export function memberRow(member) {
  return {
    accountId: member?.accountId ?? '',
    email: member?.email ?? '',
    status: member?.relationshipStatus ?? '',
    updatedAt: member?.updatedAt ?? ''
  };
}

export const memberRows = body => Array.isArray(body?.members) ? body.members.map(memberRow) : [];

export const unprocessed = body => Array.isArray(body?.unprocessedAccounts)
  ? body.unprocessedAccounts.map(item => item.accountId + ': ' + item.result) : [];

export const accountIdValid = id => typeof id === 'string' && /^[0-9]{12}$/.test(id);

// The email rules of the official AccountDetail documentation.
export function emailValid(email) {
  if (typeof email !== 'string' || email.length < 6 || email.length > 64 || !/^[\x00-\x7f]*$/.test(email)) return false;
  const parts = email.split('@');
  if (parts.length !== 2) return false;
  const [local, domain] = parts;
  if (!local || local.startsWith('.') || /[\s"'()<>[\]:,\\|%&]/.test(local)) return false;
  return /^[A-Za-z0-9.-]+$/.test(domain) && domain.includes('.') && !/^[.-]|[.-]$/.test(domain);
}

// A request slot serializes the requests of one panel. A new request aborts
// the slot's pending one; the superseded call resolves {aborted: true} and its
// caller changes nothing. Each panel owns its slot, so one panel's requests
// never cancel or hide another's.
export function createRequestSlot(request, region, onBusy = () => {}) {
  let current = null;
  return {
    busy: () => current !== null,
    abort() {
      if (current) {current.abort(); current = null; onBusy(false);}
    },
    async send(method, path, body) {
      if (current) current.abort();
      const controller = new AbortController();
      current = controller; onBusy(true);
      try {
        const response = await request(path, {method, signal: controller.signal,
          headers: {'Content-Type': 'application/json', 'X-Simulator-Service': 'guardduty', 'X-Simulator-Region': region},
          body: body === undefined ? undefined : JSON.stringify(body)});
        const data = parseBody(await response.text());
        if (current !== controller) return {aborted: true};
        return response.ok ? {ok: true, data} : {ok: false, error: errorMessage(data, response.status)};
      } catch (error) {
        if (current !== controller) return {aborted: true};
        return {ok: false, error: error.message};
      } finally {
        if (current === controller) {current = null; onBusy(false);}
      }
    }
  };
}

// Each loader returns {rows, page} on success, {error} on failure and
// {aborted: true} when superseded; a failure never becomes an empty table.
export async function loadFindingsPage(send, detector, archived, tokens, index) {
  const listed = await send('POST', detectorPath(detector, '/findings'), listFindingsBody(archived, tokens[index]));
  if (!listed.ok) return listed.aborted ? listed : {error: listed.error};
  const ids = listed.data.findingIds || [];
  let rows = [];
  if (ids.length) {
    const got = await send('POST', detectorPath(detector, '/findings/get'), {findingIds: ids});
    if (!got.ok) return got.aborted ? got : {error: got.error};
    rows = findingRows(ids, got.data);
  }
  return {rows, page: {tokens: pageTokens(tokens, index, listed.data.nextToken), index}};
}

export async function loadMembersPage(send, detector, tokens, index) {
  const listed = await send('GET', detectorPath(detector, '/member' + membersQuery(tokens[index])));
  if (!listed.ok) return listed.aborted ? listed : {error: listed.error};
  return {rows: memberRows(listed.data), page: {tokens: pageTokens(tokens, index, listed.data.nextToken), index}};
}

// runAction performs a write and then reloads. Its feedback lists every alert
// to show: a failed write, the accounts a successful write left unprocessed,
// and a failed reload, so a reload failure never hides the write's warning.
// A success message is produced only when every step succeeded.
export async function runAction(write, reload, success) {
  const written = await write();
  if (written.aborted) return {aborted: true};
  if (!written.ok) return {feedback: [{type: 'error', message: written.error}]};
  const warnings = unprocessed(written.data);
  const feedback = warnings.length ? [{type: 'warning', message: warnings.join('; ')}] : [];
  const reloaded = await reload();
  if (reloaded.aborted) return {aborted: true, written};
  if (reloaded.error) return {feedback: [...feedback, {type: 'error', message: reloaded.error}], written};
  if (!feedback.length && success) feedback.push({type: 'success', message: success});
  return {reloaded, written, feedback};
}
