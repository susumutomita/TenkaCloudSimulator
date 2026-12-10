import assert from 'node:assert/strict';
import test from 'node:test';
import {buildAuthorizationRequest, isAuthorized, parseContext, readDecision, toAttributeValue} from '../src/verified-permissions.mjs';

const form = {principalType: 'User', principalId: 'alice', actionType: 'Action', actionId: 'view', resourceType: 'Photo', resourceId: 'p1', context: ''};

test('attribute values use the AttributeValue union and refuse unsupported JSON', () => {
  assert.deepEqual(toAttributeValue({a: [1, 'x', true], b: {c: false}}),
    {record: {a: {set: [{long: 1}, {string: 'x'}, {boolean: true}]}, b: {record: {c: {boolean: false}}}}});
  assert.throws(() => toAttributeValue(1.5), /integers/);
  assert.throws(() => toAttributeValue(null), /booleans/);
  assert.throws(() => toAttributeValue(Number.MAX_SAFE_INTEGER + 2), /integers/);
  let deep = 1; for (let i = 0; i < 12; i++) deep = [deep];
  assert.throws(() => toAttributeValue(deep), /nested/);
});

test('context text is optional, must be a JSON object and is bounded', () => {
  assert.equal(parseContext('  '), undefined);
  assert.deepEqual(parseContext('{"mfa":true}'), {contextMap: {mfa: {boolean: true}}});
  for (const text of ['{', '[]', '1', 'null', '"x"', ' {"a":' + '1'.repeat(4000) + '}']) assert.throws(() => parseContext(text));
});

test('authorization request requires every entity and carries the context', () => {
  const body = buildAuthorizationRequest(' store ', {...form, context: '{"n":3}'});
  assert.deepEqual(body, {policyStoreId: 'store', principal: {entityType: 'User', entityId: 'alice'},
    action: {actionType: 'Action', actionId: 'view'}, resource: {entityType: 'Photo', entityId: 'p1'},
    context: {contextMap: {n: {long: 3}}}});
  assert.equal('context' in buildAuthorizationRequest('store', form), false);
  for (const key of Object.keys(form).filter(k => k !== 'context')) assert.throws(() => buildAuthorizationRequest('store', {...form, [key]: ' '}), /required/);
  assert.throws(() => buildAuthorizationRequest('', form), /Policy store/);
  assert.throws(() => buildAuthorizationRequest('store', {...form, principalId: 'x'.repeat(201)}), /too long/);
});

test('decisions are validated before display', () => {
  assert.deepEqual(readDecision({decision: 'ALLOW', determiningPolicies: [{policyId: 'p1'}], errors: [{errorDescription: 'e'}]}),
    {decision: 'ALLOW', determining: ['p1'], errors: ['e']});
  for (const bad of [null, {}, {decision: 'MAYBE', determiningPolicies: [], errors: []}, {decision: 'DENY', errors: []}, {decision: 'DENY', determiningPolicies: []}])
    assert.throws(() => readDecision(bad), /Invalid/);
});

test('the request is sent as the SDK sends IsAuthorized and failures surface', async () => {
  const calls = [];
  const ok = async (path, options) => {
    calls.push({path, options});
    return Response.json({decision: 'DENY', determiningPolicies: [], errors: []});
  };
  assert.equal((await isAuthorized(ok, 'us-west-2', 'store', form)).decision, 'DENY');
  assert.equal(calls[0].path, '/');
  assert.equal(calls[0].options.headers['X-Amz-Target'], 'VerifiedPermissions.IsAuthorized');
  assert.equal(calls[0].options.headers['Content-Type'], 'application/x-amz-json-1.0');
  assert.equal(calls[0].options.headers['X-Simulator-Region'], 'us-west-2');
  assert.equal(JSON.parse(calls[0].options.body).policyStoreId, 'store');
  const refused = async () => Response.json({__type: 'ResourceNotFoundException', message: 'gone'}, {status: 400});
  await assert.rejects(isAuthorized(refused, 'us-west-2', 'store', form), /gone/);
  await assert.rejects(isAuthorized(async () => { throw Error('offline'); }, 'us-west-2', 'store', form), /offline/);
  await assert.rejects(isAuthorized(ok, 'us-west-2', 'store', {...form, actionId: ''}), /required/);
  assert.equal(calls.length, 1);
});
