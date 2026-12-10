import assert from 'node:assert/strict';
import test from 'node:test';
import {GUARDDUTY_PAGE_SIZE, GUARDDUTY_SAMPLE_TYPES, accountIdValid, detectorPath, emailValid, errorMessage, findingRow, findingRows,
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
