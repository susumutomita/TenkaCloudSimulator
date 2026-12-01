import assert from 'node:assert/strict';
import {test} from 'node:test';
import {BucketConfigurationError, readBucketConfiguration} from '../src/gcp-storage-bucket-configuration.mjs';

const row = {name: 'bucket-eu.team_a', projectNumber: '18446744073709551615', location: 'US'};
const native = {
  kind: 'storage#bucket', id: row.name, name: row.name, projectNumber: row.projectNumber,
  location: 'ASIA-NORTHEAST1', storageClass: 'STANDARD', metageneration: '1',
  timeCreated: '2026-12-01T06:42:11.012345678Z', updated: '2026-12-01T06:42:11.012345678Z',
};
const json = (value, status = 200) => new Response(JSON.stringify(value), {status});
const kind = code => error => error instanceof BucketConfigurationError && error.code === code;

test('sends exactly one native read scoped to the selected bucket, displays saved metadata only', async () => {
  const {signal} = new AbortController();
  const calls = [];
  const result = await readBucketConfiguration(async (...args) => {
    calls.push(args);
    return json({...native, additionalFields: {notPartOfTheLocalUi: true}});
  }, row, signal);
  assert.deepEqual(calls, [['/_simulator/providers/gcp/storage/v1/b/bucket-eu.team_a', {method: 'GET', redirect: 'error', signal}]]);
  assert.deepEqual(result, {name:row.name, projectNumber:row.projectNumber, location:native.location,
    storageClass:native.storageClass, metageneration:native.metageneration, timeCreated:native.timeCreated, updated:native.updated});
});

test('malformed selection never acquires a fetch target', async () => {
  for (const value of [null, {}, {...row, name:'..'}, {...row, name:'other/bucket'}, {...row, name:'name%2Ftail'},
    {...row, name:'//example.com/bucket'}, {...row, name:'a'.repeat(223)}, {...row, projectNumber:1},
    {...row, projectNumber:'001'}, {...row, projectNumber:''}]) {
    await assert.rejects(readBucketConfiguration(() => assert.fail('unsafe request'), value), kind('selection'));
  }
});

test('rejects unrelated bucket or project, and malformed or undeclared metadata', async () => {
  for (const value of [null, [], {...native, kind:'storage#object'}, {...native, name:'different-bucket'},
    {...native, id:'different-bucket'}, {...native, projectNumber:'2'}, {...native, location:'https://other'},
    {...native, storageClass:'NEARLINE'}, {...native, metageneration:1}, {...native, timeCreated:null},
    {...native, updated:'arbitrary string'}]) {
    await assert.rejects(readBucketConfiguration(async () => json(value), row), kind('metadata'));
  }
  await assert.rejects(readBucketConfiguration(async () => new Response('bad json'), row), kind('metadata'));
});

test('denial or stale/not-found response cannot be rendered as metadata even if its body resembles success', async () => {
  for (const status of [403, 404, 412, 500]) {
    await assert.rejects(readBucketConfiguration(async () => ({ok:false, status, json() { assert.fail('error body decoded'); }}), row), kind('request'));
  }
  const denial = Error('403: forbidden by the existing owner transport');
  await assert.rejects(readBucketConfiguration(async () => { throw denial; }, row), error => error === denial);
});
