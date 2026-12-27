import assert from 'node:assert/strict';
import test from 'node:test';
import {objectStorageClient, sakuraObjectStorageEndpoint} from '../src/sakura-object-storage.mjs';
import {requestFailure} from '../src/request-failure.mjs';

const endpoint = '/_simulator/providers/sakura/cloud/zone/is1a/api/objectstorage/1.0/';
const scope = {console: true, service: 'Object Storage', endpoint};
const site = {id: 'tky01', region: 'jp-east-1', display_name_ja: '東京第1サイト', display_name_en_us: 'Tokyo Site #1'};
const base = site.id + '/v2/';
const account = {resource_id: '100000000001', created_at: '2026-01-01T00:00:00.000000Z'};
const quota = {num_buckets: 20, num_permissions: 30};
const bucket = {name: 'photos', resource_id: '100000000002'};
const usage = {num_objects_per_bucket: 1, amount_gib_per_bucket: 0.001};
const control = {bucket_name: bucket.name, can_read: true, can_write: false};
const input = {display_name: '閲覧用', bucket_controls: [control]};
const permission = {id: 3, ...input};
const reply = (data, status = 200) => Response.json({data}, {status});
const deleted = () => new Response(null, {status: 204});
const failure = status => requestFailure({status, text: '{"error":{"message":"Native refusal"}}'});
const invalid = /Invalid Object Storage/;

test('only the fixed management API and native, bounded resource inputs are allowed', async () => {
  const capabilities = {providers: ['sakura'], sakuraObjectStorage: scope};
  assert.equal(sakuraObjectStorageEndpoint(capabilities), endpoint);
  assert.equal(sakuraObjectStorageEndpoint({...capabilities, providers: ['aws']}), null);
  for (const change of [{console: 1}, {service: 'IaaS Disk configuration'}, {endpoint: 'https://other.invalid' + endpoint},
    {endpoint: endpoint + '?zone=x'}, {endpoint: endpoint.replace('is1a', 'tk1a')}]) {
    assert.equal(sakuraObjectStorageEndpoint({...capabilities, sakuraObjectStorage: {...scope, ...change}}), null);
  }
  const client = objectStorageClient(() => assert.fail('Unexpected request'));
  for (const id of ['isk01/../tky01', 'is1a', [site.id]]) await assert.rejects(client.deleteBucket(id, bucket.name), invalid);
  for (const name of ['ab', '-bad', 'bad-', 'a'.repeat(64), 'abc/keys', 'abc?', [bucket.name]]) {
    await assert.rejects(client.createBucket(site.id, name), invalid);
  }
  for (const id of [0, 1.5, '3', '3/keys', 2 ** 53]) await assert.rejects(client.deletePermission(site.id, id), invalid);
  for (const change of [{id: 2}, {display_name: ''}, {display_name: 'a\nb'}, {display_name: '界'.repeat(256)},
    {bucket_controls: [control, control]}, {bucket_controls: [{...control, can_read: 1}]},
    {bucket_controls: [{...control, extra: true}]}]) {
    await assert.rejects(client.createPermission(site.id, {...input, ...change}), invalid);
  }
});

test('site management sends scoped requests, including cluster_id on delete, and projects only console fields', async () => {
  const signal = new AbortController().signal;
  const cluster = {cluster_id: site.id};
  const updated = {...input, bucket_controls: []};
  const expected = [
    ['GET', 'fed/v1/clusters', reply([{...site, s3_endpoint: 'unused'}])],
    ['POST', base + 'account', reply(account, 201)],
    ['PUT', 'fed/v1/buckets/photos', reply({...cluster, name: bucket.name}, 201), cluster],
    ['POST', base + 'permissions', reply(permission, 201), input],
    ['GET', base + 'account', reply({...account, code: 'unused'})],
    ['GET', base + 'quota', reply({...quota, num_root_keys: 1})],
    ['GET', base + 'buckets', reply([{...bucket, plan: {}}])],
    ['GET', base + 'permissions', reply([{...permission, created_at: account.created_at,
      bucket_controls: [{...control, created_at: account.created_at}]}])],
    ['GET', base + 'buckets/photos/usage', reply({...usage, extra: true})],
    ['PUT', base + 'permissions/3', reply({id: 3, ...updated}), updated],
    ['DELETE', base + 'permissions/3', deleted()],
    ['DELETE', 'fed/v1/buckets/photos', deleted(), cluster],
    ['DELETE', base + 'account', deleted()]
  ];
  const client = objectStorageClient(async (path, options) => {
    const [method, suffix, response, body] = expected.shift();
    const headers = {Authorization: 'Basic ' + btoa('TCSIMSAKURA:dummy-local-only')};
    if (body) headers['Content-Type'] = 'application/json';
    assert.equal(path, endpoint + suffix);
    assert.equal(options.signal, signal);
    assert.deepEqual(options, {method, headers, redirect: 'error', signal, ...(body ? {body: JSON.stringify(body)} : {})});
    return response;
  }, signal);
  assert.deepEqual(await client.sites(), [site]);
  await client.createAccount(site.id);
  await client.createBucket(site.id, bucket.name);
  await client.createPermission(site.id, input);
  assert.deepEqual(await client.overview(site.id), {account, quota, buckets: [bucket], permissions: [permission]});
  assert.deepEqual(await client.usage(site.id, bucket.name), usage);
  await client.updatePermission(site.id, 3, updated);
  await client.deletePermission(site.id, 3);
  await client.deleteBucket(site.id, bucket.name);
  await client.deleteAccount(site.id);
  assert.equal(expected.length, 0);
});

test('only a missing site account offers registration, other failures retain their status', async () => {
  const missing = failure(404), denied = failure(403), conflict = failure(409);
  const client = objectStorageClient(async path => {
    if (path === endpoint + base + 'quota') return reply(quota);
    throw missing;
  });
  assert.deepEqual(await client.overview(site.id), {account: null, buckets: [], permissions: [], quota});
  await assert.rejects(client.usage(site.id, bucket.name), e => e === missing);
  await assert.rejects(objectStorageClient(async path => {
    if (path.endsWith('/account')) return reply(account);
    throw missing;
  }).overview(site.id), e => e === missing);
  await assert.rejects(objectStorageClient(async () => { throw denied; }).overview(site.id), e => e === denied);
  await assert.rejects(objectStorageClient(async () => { throw conflict; }).deleteAccount(site.id), e => e === conflict);
});

test('reject inconsistent or incomplete responses and unconfirmed changes', async () => {
  const read = overrides => {
    const result = {account, quota, buckets: [bucket], permissions: [permission], ...overrides};
    return objectStorageClient(async path => reply(result[path.slice((endpoint + base).length)])).overview(site.id);
  };
  for (const change of [{account: null}, {quota: {}}, {buckets: [bucket, bucket]}, {buckets: []},
    {permissions: [permission, permission]}, {permissions: [{...permission, bucket_controls: null}]}]) {
    await assert.rejects(read(change), invalid);
  }
  const client = objectStorageClient(async () => reply({...permission, id: 4}));
  await assert.rejects(client.updatePermission(site.id, 3, input), invalid);
  const stale = objectStorageClient(async () => reply({...permission, bucket_controls: [{...control, can_write: true}]}));
  await assert.rejects(stale.updatePermission(site.id, 3, input), invalid);
  await assert.rejects(client.usage(site.id, bucket.name), invalid);
  await assert.rejects(client.deleteAccount(site.id), invalid);
  await assert.rejects(objectStorageClient(async () => reply({name: bucket.name, cluster_id: 'isk01'}, 201))
    .createBucket(site.id, bucket.name), invalid);
});
