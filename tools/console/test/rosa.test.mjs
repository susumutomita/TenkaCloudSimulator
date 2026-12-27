import assert from 'node:assert/strict';
import test from 'node:test';
import {draftIssue, rosaClient, rosaScope} from '../src/rosa.mjs';

const endpoint = '/_simulator/providers/rosa/api/clusters_mgmt/v1/clusters';
const scope = {endpoint, console: true, provisioning: false, regions: ['us-east-1', 'us-west-2']};
const draft = {name: 'lab-example', region: 'us-east-1', multi: false, role: 'lab-role', workers: '2'};
const input = {name: draft.name, product: {id: 'rosa'}, region: {id: draft.region}, multi_az: false, nodes: {compute: 2},
  aws: {account_id: '000000000000', sts: {role_arn: 'arn:aws:iam::000000000000:role/lab-role'}}};
const id = 'abcd'.repeat(8);
const record = {...input, kind: 'Cluster', id, state: 'pending', creation_timestamp: '2026-01-12T00:00:00.123456789Z'};
const page = {kind: 'ClusterList', page: 1, size: 1, total: 1, items: [record]};

test('ROSA is available only at its local endpoint outside a scoped handoff', () => {
  const enabled = {providers: ['rosa'], rosa: scope};
  assert.equal(rosaScope(enabled), scope);
  assert.equal(rosaScope({...enabled, providers: ['aws']}), null);
  assert.equal(rosaScope({...enabled, consoleScope: {instanceId: 'i-local'}}), null);
  for (const change of [{console: false}, {provisioning: true}, {regions: ['us-east-1', 'us-east-1']},
    {endpoint: 'https://other.invalid' + endpoint}, {endpoint: endpoint + '/..'}]) {
    assert.equal(rosaScope({...enabled, rosa: {...scope, ...change}}), null);
  }
});

test('only valid local settings, worker changes and confirmed deletes reach the transport', async () => {
  const api = rosaClient(() => assert.fail('Unexpected request'));
  for (const invalid of [{name: '-name'}, {name: 'a'.repeat(16)}, {role: 'role/path'}, {workers: '2.5'}, {workers: '13'},
    {workers: '1'}, {region: 'unknown'}, {multi: true, workers: '4'}]) {
    await assert.rejects(api.save({...draft, ...invalid}), /Invalid ROSA/);
  }
  assert.equal(draftIssue({...draft, multi: true, workers: '12'}), '');
  assert.equal(draftIssue({workers: '4'}, {multi: true}), 'workers');
  assert.equal(draftIssue({workers: '4'}, {workers: 4, multi: false}), 'unchanged');
  await assert.rejects(api.detail('../other'), /Invalid ROSA/);
  await assert.rejects(api.remove(record, 'wrong'), /Invalid ROSA/);
});

test('cluster calls use one local endpoint and project desired worker count only on edit', async () => {
  const signal = new AbortController().signal;
  const sent = [];
  const updated = {...record, nodes: {compute: 4}};
  const responses = [Response.json(record, {status: 201}), Response.json(page), Response.json(record),
    Response.json(updated), new Response(null, {status: 204})];
  const client = rosaClient(async (url, options, ...rest) => {
    assert.equal(options.signal, signal);
    assert.equal(options.redirect, 'error');
    assert.deepEqual(rest, []);
    assert.deepEqual(options.headers, options.body ? {'Content-Type': 'application/json'} : undefined);
    sent.push([options.method, url, options.body && JSON.parse(options.body)]);
    return responses.shift();
  }, signal);
  assert.equal(await client.save({...draft, owner: 'ignored'}), id);
  const [listed] = await client.list();
  const row = await client.detail(id);
  assert.deepEqual(row, listed);
  assert.equal(row.role, input.aws.sts.role_arn);
  assert.equal(await client.save({...draft, workers: '4', name: 'ignored'}, row), id);
  await client.remove(row, row.name);
  const path = endpoint + '/' + id;
  assert.deepEqual(sent, [
    ['POST', endpoint, input], ['GET', endpoint, undefined], ['GET', path, undefined],
    ['PATCH', path, {nodes: {compute: 4}}], ['DELETE', path, undefined]
  ]);
});

test('inconsistent details, partial lists and unconfirmed changes fail closed', async () => {
  const reply = value => rosaClient(async () => Response.json(value));
  for (const change of [{state: 'ready'}, {id: 'f'.repeat(32)}, {multi_az: true}, {product: {id: 'other'}}]) {
    await assert.rejects(reply({...record, ...change}).detail(id), /Invalid ROSA/);
  }
  await assert.rejects(reply({...page, total: 2}).list(), /Invalid ROSA/);
  await assert.rejects(reply({...page, items: [record, record], total: 2, size: 2}).list(), /Invalid ROSA/);
  await assert.rejects(reply(record).save({...draft, workers: '4'}, {id, workers: 2, multi: false}), /Invalid ROSA/);
  await assert.rejects(reply(record).remove(record, record.name), /Invalid ROSA/);
});
