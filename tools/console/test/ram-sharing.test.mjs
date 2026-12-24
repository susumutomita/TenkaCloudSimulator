import assert from 'node:assert/strict';
import test from 'node:test';
import {loadPage, pageInput, ramCall, recordToken, validPrincipal, validResource, when} from '../src/ram-sharing.mjs';

test('principals are 12-digit account IDs', () => {
  assert.equal(validPrincipal('123456789012'), true);
  for (const bad of ['', '12345678901', '1234567890123', 'arn:aws:iam::123456789012:root', '12345678901a'])
    assert.equal(validPrincipal(bad), false);
});

test('resources are ARNs of a Region and an account', () => {
  assert.equal(validResource('arn:aws:ec2:us-east-1:000000000000:transit-gateway/tgw-0123456789abcdef0'), true);
  for (const bad of ['', 'tgw-0123456789abcdef0', 'arn:aws:s3:::bucket', 'arn:aws:ec2:us-east-1:000000000000:'])
    assert.equal(validResource(bad), false);
});

test('paging keeps the first page tokenless and stores each token at the next index, twice', () => {
  let tokens = [undefined];
  assert.deepEqual(pageInput({associationType: 'PRINCIPAL'}, tokens, 0), {associationType: 'PRINCIPAL', maxResults: 20});
  tokens = recordToken(tokens, 0, 'one');
  assert.deepEqual(pageInput({}, tokens, 1), {maxResults: 20, nextToken: 'one'});
  tokens = recordToken(tokens, 1, 'two');
  assert.deepEqual(tokens, [undefined, 'one', 'two']);
  assert.deepEqual(pageInput({}, tokens, 2), {maxResults: 20, nextToken: 'two'});
  // Reloading an earlier page drops the tokens of the later ones; the last page has none.
  assert.deepEqual(recordToken(tokens, 1, undefined), [undefined, 'one']);
  assert.throws(() => pageInput({}, [undefined], 1), /token is missing/);
  assert.throws(() => recordToken([undefined], 0, ''), /Invalid RAM page token/);
});

const respond = (status, body) => async () => ({ok: status < 400, status, text: async () => body});

test('calls use the lower-case operation path and the ram service header', async () => {
  let seen;
  const request = async (path, init) => {seen = {path, init}; return {ok: true, status: 200, text: async () => '{"resourceShareAssociations":[]}'};};
  const out = await ramCall(request, 'us-east-1', 'GetResourceShareAssociations', {associationType: 'PRINCIPAL'});
  assert.deepEqual(out, {resourceShareAssociations: []});
  assert.equal(seen.path, '/getresourceshareassociations');
  assert.equal(seen.init.headers['X-Simulator-Service'], 'ram');
  assert.equal(seen.init.headers['X-Simulator-Region'], 'us-east-1');
  assert.deepEqual(JSON.parse(seen.init.body), {associationType: 'PRINCIPAL'});
});

test('errors, unknown operations, empty bodies and malformed responses are refused', async () => {
  await assert.rejects(ramCall(respond(400, '{"message":"no"}'), 'r', 'AssociateResourceShare', {}), /no/);
  await assert.rejects(ramCall(respond(500, ''), 'r', 'AssociateResourceShare', {}), /HTTP 500/);
  await assert.rejects(ramCall(respond(204, ''), 'r', 'AssociateResourceShare', {}), /Invalid RAM response/);
  await assert.rejects(ramCall(respond(200, '{}'), 'r', 'AcceptResourceShareInvitation', {}), /Invalid RAM response/);
  await assert.rejects(ramCall(respond(200, '{}'), 'r', 'ListResources', {}), /Unknown RAM operation/);
});

test('epoch seconds become ISO times', () => {
  assert.equal(when(1793966400.123), '2026-11-06T12:00:00.123Z');
  assert.equal(when(undefined), '');
});

test('a failed table keeps its own error while another table loads', async () => {
  const request = async path => path === '/getresourceshareinvitations'
    ? {ok: false, status: 403, text: async () => '{"message":"denied"}'}
    : {ok: true, status: 200, text: async () => '{"resourceShareAssociations":[{"associatedEntity":"123456789012"}],"nextToken":"t1"}'};
  const invitations = await loadPage(request, 'r', 'GetResourceShareInvitations', {}, [undefined], 0);
  const associations = await loadPage(request, 'r', 'GetResourceShareAssociations', {associationType: 'PRINCIPAL'}, [undefined], 0);
  assert.deepEqual(invitations, {rows: [], tokens: [undefined], error: 'denied'});
  assert.equal(associations.error, '');
  assert.equal(associations.rows.length, 1);
  assert.deepEqual(associations.tokens, [undefined, 't1']);
  const controller = new AbortController(); controller.abort();
  assert.equal(await loadPage(async () => {throw Error('aborted');}, 'r', 'GetResourceShareInvitations', {}, [undefined], 0, controller.signal), null);
});

test('a failed later page keeps the tokens up to its own index and no more', async () => {
  const request = async () => ({ok: false, status: 500, text: async () => '{"message":"broken"}'});
  const result = await loadPage(request, 'r', 'GetResourceShareAssociations', {associationType: 'PRINCIPAL'}, [undefined, 'one', 'two'], 1);
  assert.deepEqual(result, {rows: [], tokens: [undefined, 'one'], error: 'broken'});
});
