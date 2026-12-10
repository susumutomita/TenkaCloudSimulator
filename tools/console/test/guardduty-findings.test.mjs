import assert from 'node:assert/strict';
import test from 'node:test';
import {createRequestSlot, loadFindingsPage, loadMembersPage, runAction, GUARDDUTY_PAGE_SIZE, GUARDDUTY_SAMPLE_TYPES, accountIdValid, detectorPath, emailValid, errorMessage, findingRow, findingRows,
  listFindingsBody, memberRows, membersQuery, pageTokens, parseBody, severityLevel, unprocessed} from '../src/guardduty-findings.mjs';

test('severity levels follow the documented ranges', () => {
  assert.equal(severityLevel(1), 'Low');
  assert.equal(severityLevel(3.9), 'Low');
  assert.equal(severityLevel(4), 'Medium');
  assert.equal(severityLevel(6.9), 'Medium');
  assert.equal(severityLevel(7), 'High');
  assert.equal(severityLevel(8.9), 'High');
  assert.equal(severityLevel(9), 'Critical');
  assert.equal(severityLevel(undefined), '');
  assert.equal(severityLevel(NaN), '');
});

test('list requests use the documented page size, status criterion and token', () => {
  assert.deepEqual(listFindingsBody('all', ''), {maxResults: GUARDDUTY_PAGE_SIZE, sortCriteria: {attributeName: 'updatedAt', orderBy: 'DESC'}});
  assert.deepEqual(listFindingsBody('true', 't1').findingCriteria, {criterion: {'service.archived': {eq: ['true']}}});
  assert.equal(listFindingsBody('false', 't1').nextToken, 't1');
  assert.equal(membersQuery(''), '?onlyAssociated=false&maxResults=50');
  assert.equal(membersQuery('1.ab'), '?onlyAssociated=false&maxResults=50&nextToken=1.ab');
  assert.equal(detectorPath('a'.repeat(32), '/findings'), '/detector/' + 'a'.repeat(32) + '/findings');
  assert.throws(() => detectorPath('../x'));
});

test('page tokens keep the first page tokenless and store each next token at the next index', () => {
  let tokens = pageTokens([''], 0, 'p2');
  assert.deepEqual(tokens, ['', 'p2']);
  tokens = pageTokens(tokens, 1, 'p3');
  assert.deepEqual(tokens, ['', 'p2', 'p3']);
  // Returning to page one keeps the known tokens; a last page adds none.
  assert.deepEqual(pageTokens(tokens, 0, 'p2'), ['', 'p2']);
  assert.deepEqual(pageTokens(['', 'p2', 'p3'], 2, undefined), ['', 'p2', 'p3']);
});

test('finding rows report only what the service returned, in listed order', () => {
  const wire = {id: 'b', type: GUARDDUTY_SAMPLE_TYPES[0], severity: 2, resource: {resourceType: 'AccessKey'},
    service: {archived: true, userFeedback: 'USEFUL', additionalInfo: {value: '{"sample":true}'}},
    createdAt: '2026-11-06T12:00:00.123Z', updatedAt: '2026-11-06T12:00:00.123Z'};
  assert.deepEqual(findingRow(wire), {id: 'b', type: GUARDDUTY_SAMPLE_TYPES[0], severity: 2, level: 'Low', resourceType: 'AccessKey',
    archived: true, feedback: 'USEFUL', sample: true, createdAt: wire.createdAt, updatedAt: wire.updatedAt});
  assert.deepEqual(findingRow({id: 'x'}), {id: 'x', type: '', severity: null, level: '', resourceType: '', archived: false, feedback: '', sample: false, createdAt: '', updatedAt: ''});
  const rows = findingRows(['c', 'b', 'a'], {findings: [{id: 'a'}, wire]});
  assert.deepEqual(rows.map(r => r.id), ['b', 'a']);
  assert.deepEqual(findingRows(['a'], {}), []);
});

test('member rows, unprocessed accounts and input rules', () => {
  assert.deepEqual(memberRows({members: [{accountId: '111111111111', email: 'm@example.com', relationshipStatus: 'Created', updatedAt: 'x'}]}),
    [{accountId: '111111111111', email: 'm@example.com', status: 'Created', updatedAt: 'x'}]);
  assert.deepEqual(memberRows({}), []);
  assert.deepEqual(unprocessed({unprocessedAccounts: [{accountId: '000000000000', result: 'self'}]}), ['000000000000: self']);
  assert.deepEqual(unprocessed({}), []);
  assert.equal(accountIdValid('111111111111'), true);
  for (const id of ['11111111111', '11111111111a', '', undefined]) assert.equal(accountIdValid(id), false);
  assert.equal(emailValid('a@b.co'), true);
  for (const email of ['a@b.c', 'a'.repeat(59) + '@b.com', 'ab@c@d.com', 'abcdef.com', 'ä1@example.com', 'a b@example.com', 'a(b@example.com',
    '.ab@example.com', 'ab@exa_mple.com', 'ab@.example.com', 'ab@example.com-', 'ab@examplecom', '@abcdexample.com', undefined]) {
    assert.equal(emailValid(email), false, email);
  }
});

test('responses with an empty body and errors are handled', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody('{"a":1}'), {a: 1});
  assert.equal(errorMessage({message: 'missing detector'}, 400), 'missing detector');
  assert.equal(errorMessage({Message: 'unknown member'}, 400), 'unknown member');
  assert.equal(errorMessage(null, 500), 'HTTP 500');
});

const reply = (status, body) => ({ok: status >= 200 && status < 300, status, text: async () => body === undefined ? '' : JSON.stringify(body)});
const detector = 'a'.repeat(32);

test('a failed ListFindings is reported as an error, never as an empty table', async () => {
  const slot = createRequestSlot(async () => reply(403, {message: 'denied by an explicit deny'}), 'us-east-1');
  const result = await loadFindingsPage(slot.send, detector, 'false', [''], 0);
  assert.deepEqual(result, {error: 'denied by an explicit deny'});
  // A failed GetFindings after a successful list is reported too.
  let call = 0;
  const second = createRequestSlot(async () => ++call === 1 ? reply(200, {findingIds: ['x']}) : reply(500, {message: 'storage'}), 'us-east-1');
  assert.deepEqual(await loadFindingsPage(second.send, detector, 'false', [''], 0), {error: 'storage'});
  const members = createRequestSlot(async () => reply(400, {Message: 'missing detector'}), 'us-east-1');
  assert.deepEqual(await loadMembersPage(members.send, detector, [''], 0), {error: 'missing detector'});
});

test('a success message never hides a failed reload, and warnings report unprocessed accounts', async () => {
  let call = 0;
  const slot = createRequestSlot(async () => ++call === 1 ? reply(200, '') : reply(403, {message: 'list denied'}), 'us-east-1');
  const outcome = await runAction(() => slot.send('POST', '/x', {}), () => loadFindingsPage(slot.send, detector, 'false', [''], 0), 'Sample finding generated');
  assert.deepEqual(outcome.feedback, [{type: 'error', message: 'list denied'}]);
  const failedWrite = await runAction(async () => ({ok: false, error: 'bad type'}), async () => assert.fail('no reload after a failed write'), 'done');
  assert.deepEqual(failedWrite.feedback, [{type: 'error', message: 'bad type'}]);
  const ok = await runAction(async () => ({ok: true, data: {}}), async () => ({rows: [], page: {tokens: [''], index: 0}}), 'done');
  assert.deepEqual(ok.feedback, [{type: 'success', message: 'done'}]);
  const warned = await runAction(async () => ({ok: true, data: {unprocessedAccounts: [{accountId: '000000000000', result: 'self'}]}}),
    async () => ({rows: [], page: {tokens: [''], index: 0}}), 'done');
  assert.deepEqual(warned.feedback, [{type: 'warning', message: '000000000000: self'}]);
  const silent = await runAction(async () => ({ok: true, data: {}}), async () => ({rows: [], page: {tokens: [''], index: 0}}));
  assert.deepEqual(silent.feedback, []);
});

test('a failed reload after CreateMembers keeps the unprocessed-account warning beside the reload error', async () => {
  let call = 0;
  const slot = createRequestSlot(async () => ++call === 1
    ? reply(200, {unprocessedAccounts: [{accountId: '000000000000', result: 'The request is rejected because the account is the administrator account.'}]})
    : reply(500, {message: 'storage'}), 'us-east-1');
  const outcome = await runAction(() => slot.send('POST', detectorPath(detector, '/member'), {accountDetails: []}),
    () => loadMembersPage(slot.send, detector, [''], 0), 'Member account added');
  assert.deepEqual(outcome.feedback, [
    {type: 'warning', message: '000000000000: The request is rejected because the account is the administrator account.'},
    {type: 'error', message: 'storage'},
  ]);
  assert.equal(outcome.reloaded, undefined);
  assert.equal(outcome.written.ok, true);
});

test('a request superseded after its response arrived publishes nothing, even when it succeeded', async () => {
  const bodies = [];
  // The fake response ignores the abort signal, so only the slot's own check can drop the older answer.
  const request = async () => ({ok: true, status: 200, text: () => new Promise(resolve => bodies.push(resolve))});
  const busy = [];
  const slot = createRequestSlot(request, 'us-east-1', value => busy.push(value));
  const older = slot.send('POST', '/detector/' + detector + '/findings', {});
  await new Promise(resolve => setImmediate(resolve));
  const newer = slot.send('POST', '/detector/' + detector + '/findings', {});
  await new Promise(resolve => setImmediate(resolve));
  bodies[0](JSON.stringify({findingIds: ['stale']}));
  assert.deepEqual(await older, {aborted: true});
  assert.equal(slot.busy(), true, 'the superseded request must not clear the newer one');
  bodies[1](JSON.stringify({findingIds: ['fresh']}));
  assert.deepEqual(await newer, {ok: true, data: {findingIds: ['fresh']}});
  assert.equal(slot.busy(), false);
  assert.deepEqual(busy, [true, true, false]);
});

test('requests of one panel never discard another panel; a newer request in a slot supersedes the older one', async () => {
  const pending = [];
  const request = (path, init) => new Promise((resolve, reject) => {
    pending.push({path, resolve});
    init.signal.addEventListener('abort', () => reject(new Error('aborted')));
  });
  const busy = [];
  const members = createRequestSlot(request, 'us-east-1', value => busy.push(value));
  const findings = createRequestSlot(request, 'us-east-1');
  const memberReload = members.send('GET', '/detector/' + detector + '/member');
  assert.equal(members.busy(), true);
  const findingSwitch = findings.send('POST', '/detector/' + detector + '/findings', {});
  pending[1].resolve(reply(200, {findingIds: []}));
  pending[0].resolve(reply(200, {members: [{accountId: '111111111111'}]}));
  assert.deepEqual(await memberReload, {ok: true, data: {members: [{accountId: '111111111111'}]}});
  assert.deepEqual(await findingSwitch, {ok: true, data: {findingIds: []}});
  assert.equal(members.busy(), false);
  assert.deepEqual(busy, [true, false]);
  // Within one slot the older request is aborted and reports it.
  const older = findings.send('GET', '/a');
  const newer = findings.send('GET', '/b');
  pending[3].resolve(reply(200, {value: 'b'}));
  assert.deepEqual(await older, {aborted: true});
  assert.deepEqual(await newer, {ok: true, data: {value: 'b'}});
  assert.equal(findings.busy(), false);
});
