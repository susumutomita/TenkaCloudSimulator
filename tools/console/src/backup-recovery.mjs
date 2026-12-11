// Pure helpers of the AWS Backup recovery panel. Backups copy Amazon Timestream
// for LiveAnalytics tables; a restore writes the copy into a new table.

export const SERVICE = 'backup';

// The official REST routes of the operations the panel calls (botocore
// backup-2018-11-15). Members not in the path or query go in the JSON body.
const ROUTES = {
  ListBackupVaults: {method: 'GET', path: () => '/backup-vaults/', query: {NextToken: 'nextToken', MaxResults: 'maxResults'}},
  ListRecoveryPointsByBackupVault: {method: 'GET', path: i => '/backup-vaults/' + encodeURIComponent(i.BackupVaultName) + '/recovery-points/', query: {NextToken: 'nextToken', MaxResults: 'maxResults'}},
  DeleteRecoveryPoint: {method: 'DELETE', path: i => '/backup-vaults/' + encodeURIComponent(i.BackupVaultName) + '/recovery-points/' + encodeURIComponent(i.RecoveryPointArn), query: {}},
  StartBackupJob: {method: 'PUT', path: () => '/backup-jobs', query: {}},
  ListBackupJobs: {method: 'GET', path: () => '/backup-jobs/', query: {NextToken: 'nextToken', MaxResults: 'maxResults'}},
  StartRestoreJob: {method: 'PUT', path: () => '/restore-jobs', query: {}},
  DescribeRestoreJob: {method: 'GET', path: i => '/restore-jobs/' + encodeURIComponent(i.RestoreJobId), query: {}},
  ListRestoreJobs: {method: 'GET', path: () => '/restore-jobs/', query: {NextToken: 'nextToken', MaxResults: 'maxResults'}},
};
const IN_PATH = new Set(['BackupVaultName', 'RecoveryPointArn', 'RestoreJobId']);

// The path and fetch options of one AWS Backup request.
export function backupRequest(operation, input, region) {
  const route = ROUTES[operation];
  const query = new URLSearchParams();
  const body = {};
  for (const [name, value] of Object.entries(input)) {
    if (route.query[name]) query.append(route.query[name], String(value));
    else if (!(IN_PATH.has(name) && route.method !== 'PUT')) body[name] = value;
  }
  const headers = {'X-Simulator-Service': SERVICE, 'X-Simulator-Region': region};
  const options = {method: route.method, headers};
  if (Object.keys(body).length) {
    headers['Content-Type'] = 'application/json';
    options.body = JSON.stringify(body);
  }
  const search = query.toString();
  return {path: route.path(input) + (search ? '?' + search : ''), options};
}

// A success may carry an empty body (DeleteRecoveryPoint).
export function parseBody(text) {
  return text ? JSON.parse(text) : {};
}

// tokens[i] is the token that fetches page i; page 0 is fetched without one.
export function storeNextToken(tokens, index, next) {
  const out = tokens.slice(0, index + 1);
  if (next) out[index + 1] = next;
  return out;
}

export function pageRequest(tokens, index, maxResults, extra = {}) {
  const input = {...extra, MaxResults: maxResults};
  if (index > 0) input.NextToken = tokens[index];
  return input;
}

export function hasNext(tokens, index) {
  return typeof tokens[index + 1] === 'string' && tokens[index + 1] !== '';
}

// Every vault name, following NextToken until the last page.
export async function listVaults(call) {
  const names = [];
  let token;
  do {
    const page = await call('ListBackupVaults', token ? {NextToken: token} : {});
    for (const vault of page.BackupVaultList || []) names.push({name: vault.BackupVaultName, points: vault.NumberOfRecoveryPoints ?? 0});
    token = page.NextToken;
  } while (token);
  return names;
}

// One page of a vault's recovery points and the tokens after it.
export async function loadPoints(call, vault, tokens, index, maxResults) {
  const page = await call('ListRecoveryPointsByBackupVault', pageRequest(tokens, index, maxResults, {BackupVaultName: vault}));
  return {rows: pointRows(page), tokens: storeNextToken(tokens, index, page.NextToken)};
}

// One page of backup or restore jobs.
export async function loadJobs(call, operation, tokens, index, maxResults) {
  const page = await call(operation, pageRequest(tokens, index, maxResults));
  const rows = operation === 'ListRestoreJobs' ? restoreJobRows(page) : backupJobRows(page);
  return {rows, tokens: storeNextToken(tokens, index, page.NextToken)};
}

// One list of the panel: its value, or the error that stopped it. A failed
// list never hides the others.
export async function section(load) {
  try {
    return {value: await load(), error: ''};
  } catch (error) {
    return {value: null, error: error.message};
  }
}

// The recovery point table after reading the page at index: that page's rows
// and tokens at that index, or, when the read failed, the page already shown
// with the error.
export function pointsAfter(shown, page, index) {
  return page.value ? {...page.value, index, error: ''} : {...shown, error: page.error};
}

// Load the vaults, the chosen vault's recovery points and one page of jobs,
// each independently. When the vault list fails, the vault already chosen is
// still read.
export async function loadPanel(call, vault, operation, maxResults) {
  const vaults = await section(() => listVaults(call));
  const names = vaults.value ? vaults.value.map(v => v.name) : [];
  const chosen = vaults.value ? (names.includes(vault) ? vault : (names[0] || '')) : vault;
  const points = chosen ? await section(() => loadPoints(call, chosen, [], 0, maxResults)) : {value: {rows: [], tokens: []}, error: ''};
  const jobs = await section(() => loadJobs(call, operation, [], 0, maxResults));
  return {vaults, chosen, points, jobs};
}

// Run one write, then reload. The write's outcome is the feedback; a reload
// failure only marks the list it stopped.
export async function writeThenReload(write, reload) {
  const feedback = await write();
  const lists = await reload();
  return {feedback, lists};
}

// The IdempotencyToken of one user action: the same request retried keeps its
// token, a changed request gets a new one.
export function actionToken(pending, input, random = () => crypto.randomUUID()) {
  const key = JSON.stringify(input);
  return pending && pending.key === key ? pending : {key, token: random()};
}

// Timestamps arrive as epoch seconds.
export function formatTime(seconds) {
  return typeof seconds === 'number' ? new Date(seconds * 1000).toISOString() : '';
}

export function pointRows(response) {
  return (response?.RecoveryPoints || []).map(p => ({
    arn: p.RecoveryPointArn, resource: p.ResourceArn, type: p.ResourceType, status: p.Status,
    created: formatTime(p.CreationDate), deleteAt: formatTime(p.CalculatedLifecycle?.DeleteAt), size: p.BackupSizeInBytes ?? 0
  }));
}

export function backupJobRows(response) {
  return (response?.BackupJobs || []).map(j => ({
    id: j.BackupJobId, state: j.State, vault: j.BackupVaultName, resource: j.ResourceArn, point: j.RecoveryPointArn,
    created: formatTime(j.CreationDate), message: j.StatusMessage || ''
  }));
}

export function restoreJobRows(response) {
  return (response?.RestoreJobs || []).map(j => ({
    id: j.RestoreJobId, state: j.Status, point: j.RecoveryPointArn, resource: j.CreatedResourceArn || '',
    created: formatTime(j.CreationDate), message: j.StatusMessage || ''
  }));
}

export function statusType(state) {
  return {COMPLETED: 'success', AVAILABLE: 'success', FAILED: 'error', ABORTED: 'stopped', EXPIRED: 'stopped', RUNNING: 'in-progress', CREATED: 'pending', PENDING: 'pending'}[state] || 'info';
}

const TABLE_ARN = /^arn:aws:timestream:[a-z0-9-]+:[0-9]{12}:database\/[A-Za-z0-9_.-]{1,256}\/table\/[A-Za-z0-9_.-]{1,256}$/;
const ROLE_ARN = /^arn:aws:iam::[0-9]{12}:role\/[\w+=,.@/-]{1,512}$/;
const DAYS = /^[0-9]{1,5}$/;
const NAME = /^[A-Za-z0-9_.-]{2,256}$/;
const HOURS = /^[0-9]{1,4}$/;

// Build the StartBackupJob input, or say which field is wrong.
export function backupInput({vault, resource, role, deleteAfterDays}) {
  if (!vault) return {error: 'vault'};
  const arn = (resource || '').trim();
  if (!TABLE_ARN.test(arn)) return {error: 'table'};
  const iam = (role || '').trim();
  if (!ROLE_ARN.test(iam)) return {error: 'role'};
  const input = {BackupVaultName: vault, ResourceArn: arn, IamRoleArn: iam};
  const days = (deleteAfterDays || '').trim();
  if (days) {
    if (!DAYS.test(days) || Number(days) < 1 || Number(days) > 36500) return {error: 'retention'};
    input.Lifecycle = {DeleteAfterDays: Number(days)};
  }
  return {input};
}

// Build the StartRestoreJob input for a Timestream recovery point.
export function restoreInput({point, database, table, memoryHours}) {
  if (!point) return {error: 'point'};
  const db = (database || '').trim();
  if (!/^[A-Za-z0-9_.-]{1,256}$/.test(db)) return {error: 'database'};
  const name = (table || '').trim();
  if (!NAME.test(name)) return {error: 'table'};
  const metadata = {DatabaseName: db, TableName: name};
  const hours = (memoryHours || '').trim();
  if (hours) {
    if (!HOURS.test(hours) || Number(hours) < 1 || Number(hours) > 8766) return {error: 'memory'};
    metadata.MemoryStoreRetentionPeriodInHours = String(Number(hours));
  }
  return {input: {RecoveryPointArn: point, ResourceType: 'Timestream', Metadata: metadata}};
}
