import test from 'node:test';
import assert from 'node:assert/strict';
import {actionToken, loadPanel, section, writeThenReload, backupInput, backupJobRows, backupRequest, formatTime, hasNext, listVaults, loadJobs, loadPoints, pageRequest, parseBody, pointRows, pointsAfter, restoreInput, restoreJobRows, statusType, storeNextToken} from '../src/backup-recovery.mjs';

const table = 'arn:aws:timestream:us-east-1:000000000000:database/db/table/cpu';
const role = 'arn:aws:iam::000000000000:role/backup';
const point = 'arn:aws:backup:us-east-1:000000000000:recovery-point:6A1F0C52-0F0C-4B0E-9E1A-2B54C2D8E3A1';

test('an empty success body is an empty object and a JSON body is parsed', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody('{"RestoreJobId":"x"}'), {RestoreJobId: 'x'});
});

test('the first page is tokenless and each token is kept at the next page index through two Next steps', () => {
  let tokens = [];
  assert.deepEqual(pageRequest(tokens, 0, 5, {BackupVaultName: 'v'}), {BackupVaultName: 'v', MaxResults: 5});
  tokens = storeNextToken(tokens, 0, 'aaa');
  assert.equal(hasNext(tokens, 0), true);
  assert.deepEqual(pageRequest(tokens, 1, 5), {MaxResults: 5, NextToken: 'aaa'});
  tokens = storeNextToken(tokens, 1, 'bbb');
  assert.deepEqual(pageRequest(tokens, 2, 5), {MaxResults: 5, NextToken: 'bbb'});
  assert.deepEqual(pageRequest(tokens, 1, 5), {MaxResults: 5, NextToken: 'aaa'});
  tokens = storeNextToken(tokens, 2, undefined);
  assert.equal(hasNext(tokens, 2), false);
});

test('the vault list follows NextToken to the last page', async () => {
  const calls = [];
  const pages = {'': {BackupVaultList: [{BackupVaultName: 'a', NumberOfRecoveryPoints: 2}], NextToken: 't1'}, t1: {BackupVaultList: [{BackupVaultName: 'b'}]}};
  const call = async (op, input) => { calls.push([op, input]); return pages[input.NextToken || '']; };
  assert.deepEqual(await listVaults(call), [{name: 'a', points: 2}, {name: 'b', points: 0}]);
  assert.deepEqual(calls, [['ListBackupVaults', {}], ['ListBackupVaults', {NextToken: 't1'}]]);
});

test('recovery points of a vault are read with ListRecoveryPointsByBackupVault, page by page', async () => {
  const calls = [];
  const call = async (op, input) => {
    calls.push([op, input]);
    return input.NextToken ? {RecoveryPoints: [{RecoveryPointArn: 'p2', CreationDate: 1793966400.123}]}
      : {RecoveryPoints: [{RecoveryPointArn: 'p1', ResourceArn: table, ResourceType: 'Timestream', Status: 'AVAILABLE',
        CreationDate: Date.UTC(2026, 10, 6, 12) / 1000, BackupSizeInBytes: 42, CalculatedLifecycle: {DeleteAt: Date.UTC(2027, 1, 5, 12) / 1000}}], NextToken: 'n1'};
  };
  const first = await loadPoints(call, 'vault-a', [], 0, 10);
  assert.equal(first.rows.length, 1);
  assert.deepEqual(first.rows[0], {arn: 'p1', resource: table, type: 'Timestream', status: 'AVAILABLE',
    created: '2026-11-06T12:00:00.000Z', deleteAt: '2027-02-05T12:00:00.000Z', size: 42});
  assert.equal(hasNext(first.tokens, 0), true);
  const second = await loadPoints(call, 'vault-a', first.tokens, 1, 10);
  assert.equal(second.rows[0].created, '2026-11-06T12:00:00.123Z');
  assert.equal(second.rows[0].deleteAt, '');
  assert.equal(hasNext(second.tokens, 1), false);
  assert.deepEqual(calls, [['ListRecoveryPointsByBackupVault', {BackupVaultName: 'vault-a', MaxResults: 10}],
    ['ListRecoveryPointsByBackupVault', {BackupVaultName: 'vault-a', MaxResults: 10, NextToken: 'n1'}]]);
});

test('backup and restore jobs map their documented members', async () => {
  const call = async op => op === 'ListBackupJobs'
    ? {BackupJobs: [{BackupJobId: 'J1', State: 'COMPLETED', BackupVaultName: 'v', ResourceArn: table, RecoveryPointArn: point, CreationDate: 1793966400}]}
    : {RestoreJobs: [{RestoreJobId: 'R1', Status: 'FAILED', RecoveryPointArn: point, StatusMessage: 'Table x already exists.', CreationDate: 1793966400}]};
  const backups = await loadJobs(call, 'ListBackupJobs', [], 0, 10);
  assert.deepEqual(backups.rows, [{id: 'J1', state: 'COMPLETED', vault: 'v', resource: table, point, created: '2026-11-06T12:00:00.000Z', message: ''}]);
  const restores = await loadJobs(call, 'ListRestoreJobs', [], 0, 10);
  assert.deepEqual(restores.rows, [{id: 'R1', state: 'FAILED', point, resource: '', created: '2026-11-06T12:00:00.000Z', message: 'Table x already exists.'}]);
  assert.deepEqual(backupJobRows({}), []);
  assert.deepEqual(restoreJobRows(undefined), []);
  assert.deepEqual(pointRows(null), []);
  assert.equal(formatTime(undefined), '');
});

test('status indicators follow the documented states', () => {
  assert.equal(statusType('COMPLETED'), 'success');
  assert.equal(statusType('AVAILABLE'), 'success');
  assert.equal(statusType('FAILED'), 'error');
  assert.equal(statusType('PARTIAL'), 'info');
});

test('a backup needs a vault, a Timestream table ARN, an IAM role ARN and an optional retention of 1 to 36500 days', () => {
  assert.deepEqual(backupInput({vault: 'v', resource: ' ' + table + ' ', role, deleteAfterDays: ''}), {input: {BackupVaultName: 'v', ResourceArn: table, IamRoleArn: role}});
  assert.deepEqual(backupInput({vault: 'v', resource: table, role, deleteAfterDays: '30'}).input.Lifecycle, {DeleteAfterDays: 30});
  assert.deepEqual(backupInput({vault: '', resource: table, role}), {error: 'vault'});
  assert.deepEqual(backupInput({vault: 'v', resource: 'arn:aws:s3:::bucket', role}), {error: 'table'});
  assert.deepEqual(backupInput({vault: 'v', resource: table, role: 'arn:aws:iam::000000000000:user/u'}), {error: 'role'});
  for (const days of ['0', '36501', '1.5', '-1']) assert.deepEqual(backupInput({vault: 'v', resource: table, role, deleteAfterDays: days}), {error: 'retention'});
  assert.deepEqual(backupInput({vault: 'v', resource: table, role, deleteAfterDays: '36500'}).input.Lifecycle, {DeleteAfterDays: 36500});
});

test('a restore names an existing database, a new table of 2 to 256 characters and an optional memory window of 1 to 8766 hours', () => {
  assert.deepEqual(restoreInput({point, database: 'db', table: 'cpu-copy', memoryHours: '12'}),
    {input: {RecoveryPointArn: point, ResourceType: 'Timestream', Metadata: {DatabaseName: 'db', TableName: 'cpu-copy', MemoryStoreRetentionPeriodInHours: '12'}}});
  assert.deepEqual(restoreInput({point, database: 'db', table: 'cp'}).input.Metadata, {DatabaseName: 'db', TableName: 'cp'});
  assert.deepEqual(restoreInput({point: '', database: 'db', table: 'cp'}), {error: 'point'});
  assert.deepEqual(restoreInput({point, database: 'd b', table: 'cp'}), {error: 'database'});
  assert.deepEqual(restoreInput({point, database: 'db', table: 'c'}), {error: 'table'});
  for (const hours of ['0', '8767', '01x']) assert.deepEqual(restoreInput({point, database: 'db', table: 'cp', memoryHours: hours}), {error: 'memory'});
  assert.equal(restoreInput({point, database: 'db', table: 'cp', memoryHours: '8766'}).input.Metadata.MemoryStoreRetentionPeriodInHours, '8766');
});

test('each operation uses its official REST route, with paging members in the query and the rest in a JSON body', () => {
  const headers = {'X-Simulator-Service': 'backup', 'X-Simulator-Region': 'ap-northeast-1'};
  assert.deepEqual(backupRequest('ListBackupVaults', {NextToken: 'a+b'}, 'ap-northeast-1'), {path: '/backup-vaults/?nextToken=a%2Bb', options: {method: 'GET', headers}});
  assert.deepEqual(backupRequest('ListRecoveryPointsByBackupVault', {BackupVaultName: 'vault-a', MaxResults: 10, NextToken: 't'}, 'ap-northeast-1'),
    {path: '/backup-vaults/vault-a/recovery-points/?maxResults=10&nextToken=t', options: {method: 'GET', headers}});
  assert.deepEqual(backupRequest('DeleteRecoveryPoint', {BackupVaultName: 'vault-a', RecoveryPointArn: point}, 'ap-northeast-1'),
    {path: '/backup-vaults/vault-a/recovery-points/' + encodeURIComponent(point), options: {method: 'DELETE', headers}});
  const started = backupRequest('StartBackupJob', {BackupVaultName: 'v', ResourceArn: table, IamRoleArn: role}, 'ap-northeast-1');
  assert.equal(started.path, '/backup-jobs');
  assert.equal(started.options.method, 'PUT');
  assert.deepEqual(JSON.parse(started.options.body), {BackupVaultName: 'v', ResourceArn: table, IamRoleArn: role});
  assert.equal(started.options.headers['Content-Type'], 'application/json');
  const restore = backupRequest('StartRestoreJob', {RecoveryPointArn: point, Metadata: {DatabaseName: 'db', TableName: 'cp'}}, 'ap-northeast-1');
  assert.equal(restore.path, '/restore-jobs');
  assert.deepEqual(JSON.parse(restore.options.body), {RecoveryPointArn: point, Metadata: {DatabaseName: 'db', TableName: 'cp'}});
  assert.deepEqual(backupRequest('DescribeRestoreJob', {RestoreJobId: 'R1'}, 'ap-northeast-1'), {path: '/restore-jobs/R1', options: {method: 'GET', headers}});
  assert.equal(backupRequest('ListBackupJobs', {MaxResults: 10}, 'ap-northeast-1').path, '/backup-jobs/?maxResults=10');
  assert.equal(backupRequest('ListRestoreJobs', {MaxResults: 10, NextToken: 'n'}, 'ap-northeast-1').path, '/restore-jobs/?maxResults=10&nextToken=n');
});

// A fake API: every operation answers from pages unless it is denied.
function api(denied = []) {
  const calls = [];
  const call = async (op, input) => {
    calls.push(op);
    if (denied.includes(op)) throw Error('User is not authorized to perform backup:' + op);
    return {
      ListBackupVaults: {BackupVaultList: [{BackupVaultName: 'vault-a', NumberOfRecoveryPoints: 1}]},
      ListRecoveryPointsByBackupVault: {RecoveryPoints: [{RecoveryPointArn: point, Status: 'AVAILABLE'}]},
      ListBackupJobs: {BackupJobs: [{BackupJobId: 'J1', State: 'COMPLETED'}]},
      ListRestoreJobs: {RestoreJobs: []},
      StartBackupJob: {RecoveryPointArn: point},
    }[op];
  };
  return {call, calls};
}

test('a denied job list leaves the vaults and recovery points listed', async () => {
  const {call} = api(['ListBackupJobs']);
  const lists = await loadPanel(call, '', 'ListBackupJobs', 10);
  assert.deepEqual(lists.vaults, {value: [{name: 'vault-a', points: 1}], error: ''});
  assert.equal(lists.chosen, 'vault-a');
  assert.equal(lists.points.value.rows[0].arn, point);
  assert.equal(lists.points.error, '');
  assert.equal(lists.jobs.value, null);
  assert.match(lists.jobs.error, /backup:ListBackupJobs/);
});

test('a denied vault list still reads the chosen vault and the jobs', async () => {
  const {call, calls} = api(['ListBackupVaults']);
  const lists = await loadPanel(call, 'vault-a', 'ListBackupJobs', 10);
  assert.match(lists.vaults.error, /ListBackupVaults/);
  assert.equal(lists.chosen, 'vault-a');
  assert.equal(lists.points.value.rows.length, 1);
  assert.equal(lists.jobs.value.rows[0].id, 'J1');
  assert.deepEqual(calls, ['ListBackupVaults', 'ListRecoveryPointsByBackupVault', 'ListBackupJobs']);
  // Without a chosen vault nothing is read for recovery points.
  const none = await loadPanel(call, '', 'ListRestoreJobs', 10);
  assert.deepEqual(none.points, {value: {rows: [], tokens: []}, error: ''});
});

test('a reload keeps the chosen vault while it is still listed and reads its recovery points', async () => {
  const calls = [];
  const call = async (op, input) => {
    calls.push([op, input.BackupVaultName]);
    if (op === 'ListBackupVaults') return {BackupVaultList: [{BackupVaultName: 'vault-a'}, {BackupVaultName: 'vault-b'}]};
    if (op === 'ListRecoveryPointsByBackupVault') return {RecoveryPoints: [{RecoveryPointArn: 'point-of-' + input.BackupVaultName}]};
    return {BackupJobs: []};
  };
  const kept = await loadPanel(call, 'vault-b', 'ListBackupJobs', 10);
  assert.equal(kept.chosen, 'vault-b');
  assert.equal(kept.points.value.rows[0].arn, 'point-of-vault-b');
  assert.deepEqual(calls[1], ['ListRecoveryPointsByBackupVault', 'vault-b']);
  // A vault that is no longer listed gives way to the first one.
  const gone = await loadPanel(call, 'vault-deleted', 'ListBackupJobs', 10);
  assert.equal(gone.chosen, 'vault-a');
  assert.equal(gone.points.value.rows[0].arn, 'point-of-vault-a');
});

test('a recovery point page records the index it was read at, and a failed page keeps the page shown', async () => {
  const call = async (op, input) => ({RecoveryPoints: [{RecoveryPointArn: 'p-' + (input.NextToken || 'first')}],
    NextToken: {undefined: 'n1', n1: 'n2'}[input.NextToken]});
  let table = {rows: [], tokens: [], index: 0, error: ''};
  table = pointsAfter(table, await section(() => loadPoints(call, 'vault-a', table.tokens, 0, 10)), 0);
  table = pointsAfter(table, await section(() => loadPoints(call, 'vault-a', table.tokens, 1, 10)), 1);
  assert.equal(table.index, 1);
  assert.equal(table.rows[0].arn, 'p-n1');
  assert.deepEqual(table.tokens.slice(1), ['n1', 'n2']);
  assert.equal(hasNext(table.tokens, table.index), true, 'Next opens page 2');
  table = pointsAfter(table, await section(() => loadPoints(call, 'vault-a', table.tokens, 2, 10)), 2);
  assert.equal(table.index, 2);
  assert.equal(hasNext(table.tokens, table.index), false);
  const failed = pointsAfter(table, await section(async () => { throw Error('denied'); }), 1);
  assert.deepEqual(failed, {...table, error: 'denied'}, 'a failed Previous stays on page 2');
});

test('a write keeps its success message when every list of the reload is denied', async () => {
  const {call} = api(['ListBackupVaults', 'ListRecoveryPointsByBackupVault', 'ListBackupJobs']);
  const result = await writeThenReload(async () => {
    const done = await call('StartBackupJob', {});
    return {type: 'success', message: 'Backup completed: ' + done.RecoveryPointArn};
  }, () => loadPanel(call, 'vault-a', 'ListBackupJobs', 10));
  assert.deepEqual(result.feedback, {type: 'success', message: 'Backup completed: ' + point});
  assert.ok(result.lists.vaults.error && result.lists.points.error && result.lists.jobs.error);
  assert.deepEqual(await section(async () => { throw Error('boom'); }), {value: null, error: 'boom'});
});

test('a retried backup keeps its IdempotencyToken and a changed request gets a new one', () => {
  let n = 0;
  const random = () => 'token-' + (++n);
  const input = {BackupVaultName: 'v', ResourceArn: table, IamRoleArn: role};
  const first = actionToken(null, input, random);
  assert.equal(first.token, 'token-1');
  assert.equal(actionToken(first, {...input}, random), first);
  const changed = actionToken(first, {...input, BackupVaultName: 'w'}, random);
  assert.equal(changed.token, 'token-2');
  assert.match(actionToken(null, input).token, /^[0-9a-f-]{36}$/);
});
