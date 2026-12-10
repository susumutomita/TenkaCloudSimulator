import assert from 'node:assert/strict';
import test from 'node:test';
import {nextStatuses, securityIRCase, watcherProblem} from '../src/security-ir-cases.mjs';

test('self-managed case statuses offer exactly the documented transitions', () => {
  assert.deepEqual(nextStatuses('Submitted'), ['Detection and Analysis', 'Containment, Eradication and Recovery', 'Post-incident Activities']);
  assert.deepEqual(nextStatuses('Detection and Analysis'), ['Containment, Eradication and Recovery', 'Post-incident Activities']);
  assert.deepEqual(nextStatuses('Containment, Eradication and Recovery'), ['Detection and Analysis', 'Post-incident Activities']);
  assert.deepEqual(nextStatuses('Post-incident Activities'), ['Containment, Eradication and Recovery', 'Detection and Analysis']);
  for (const status of ['Closed', 'Acknowledged', 'Ready to Close', 'unknown']) assert.deepEqual(nextStatuses(status), []);
  const list = nextStatuses('Submitted'); list.push('x');
  assert.equal(nextStatuses('Submitted').length, 3);
  for (const from of ['Detection and Analysis', 'Containment, Eradication and Recovery', 'Post-incident Activities'])
    assert.ok(!nextStatuses(from).includes('Submitted') && !nextStatuses(from).includes(from));
});

test('a watcher is refused when the address is malformed, repeated or the case is full', () => {
  const have = [{email: 'a@example.com'}];
  assert.equal(watcherProblem('b@example.com', have), '');
  assert.equal(watcherProblem('A@Example.com', have), 'duplicate');
  assert.equal(watcherProblem('nope', have), 'invalid');
  assert.equal(watcherProblem('a@b', have), 'invalid');
  assert.equal(watcherProblem('x'.repeat(250) + '@e.co', have), 'invalid');
  assert.equal(watcherProblem('new@example.com', Array.from({length: 30}, (_, i) => ({email: `w${i}@example.com`}))), 'full');
  assert.equal(watcherProblem('new@example.com', undefined), '');
});

test('case requests use the official route and refuse a foreign case identifier', async () => {
  const sent = [];
  const reply = (status, body) => ({ok: status < 400, status, text: async () => JSON.stringify(body)});
  const request = async (path, init) => {
    sent.push([path, init]);
    return path.endsWith('get-case') ? reply(200, {caseArn: 'arn:aws:security-ir:us-east-1:000000000000:case/' + (sent.length === 1 ? '0123456789' : '9999999999')}) : reply(200, {});
  };
  const out = await securityIRCase(request, 'us-east-1', 'GetCase', '0123456789', null);
  assert.equal(out.caseArn.endsWith('/0123456789'), true);
  assert.equal(sent[0][0], '/v1/cases/0123456789/get-case');
  assert.equal(sent[0][1].method, 'GET');
  assert.equal(sent[0][1].body, undefined);
  await assert.rejects(securityIRCase(request, 'us-east-1', 'GetCase', '0123456789', null), /Invalid case response/);
  await securityIRCase(request, 'us-west-2', 'UpdateCaseStatus', '0123456789', {caseStatus: 'Post-incident Activities'});
  assert.equal(sent[2][0], '/v1/cases/0123456789/update-case-status');
  assert.deepEqual(JSON.parse(sent[2][1].body), {caseStatus: 'Post-incident Activities'});
  assert.equal(sent[2][1].headers['X-Simulator-Region'], 'us-west-2');
  assert.equal(sent[2][1].headers['X-Simulator-Service'], 'security-ir');
  await assert.rejects(securityIRCase(request, 'us-east-1', 'DeleteCase', '0123456789', {}), /Unknown/);
  await assert.rejects(securityIRCase(request, 'us-east-1', 'CloseCase', '../x', {}), /Unknown/);
  const failing = async () => reply(409, {message: 'closed'});
  await assert.rejects(securityIRCase(failing, 'us-east-1', 'CloseCase', '0123456789'), /closed/);
});
