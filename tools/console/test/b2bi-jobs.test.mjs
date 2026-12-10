import test from 'node:test';
import assert from 'node:assert/strict';
import {call, jobRow, lookupBody, parseBody, startBody} from '../src/b2bi-jobs.mjs';

const form = {transformerId: 'tr-abc', inputBucket: 'inbox', inputKey: 'in/a.edi', outputBucket: 'outbox', outputPrefix: 'out/'};

test('startBody builds the StartTransformerJob input and refuses what the API refuses', () => {
  assert.deepEqual(startBody(form).body, {transformerId: 'tr-abc', inputFile: {bucketName: 'inbox', key: 'in/a.edi'}, outputLocation: {bucketName: 'outbox', key: 'out/'}});
  assert.deepEqual(startBody({...form, outputPrefix: ''}).body.outputLocation, {bucketName: 'outbox', key: ''});
  for (const bad of [{transformerId: ''}, {inputBucket: 'ab'}, {inputKey: 'in/'}, {inputKey: ''}, {outputPrefix: 'out'}, {outputBucket: 'x'.repeat(64)}]) {
    assert.ok(startBody({...form, ...bad}).error, JSON.stringify(bad));
  }
});

test('lookupBody needs a 25 character job ID', () => {
  assert.ok(lookupBody('tr-abc', 'tj-short').error);
  assert.deepEqual(lookupBody(' tr-abc ', 'tj-' + 'a'.repeat(22)).body, {transformerId: 'tr-abc', transformerJobId: 'tj-' + 'a'.repeat(22)});
});

test('parseBody treats an empty body, such as a 204, as an empty object', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody('  '), {});
  assert.deepEqual(parseBody('{"status":"failed"}'), {status: 'failed'});
});

test('call sends the JSON 1.0 target and reports API errors, including an empty error body', async () => {
  const seen = [];
  const fake = (status, body) => async (path, options) => { seen.push({path, options}); return {ok: status < 300, status, text: async () => body}; };
  assert.deepEqual(await call(fake(200, '{"transformerJobId":"x"}'), 'us-east-1', 'StartTransformerJob', {a: 1}), {transformerJobId: 'x'});
  assert.equal(seen[0].options.headers['X-Amz-Target'], 'B2BI.StartTransformerJob');
  assert.equal(seen[0].options.headers['X-Simulator-Region'], 'us-east-1');
  await assert.rejects(call(fake(400, '{"Message":"nope"}'), 'us-east-1', 'GetTransformerJob', {}), /nope/);
  await assert.rejects(call(fake(404, ''), 'us-east-1', 'GetTransformerJob', {}), /HTTP 404/);
});

test('jobRow lists the output files as S3 URIs and tolerates a failed job without files', () => {
  assert.deepEqual(jobRow('tr-1', 'tj-1', {status: 'succeeded', message: 'm', outputFiles: [{bucketName: 'b', key: 'k/a.json'}]}).files, ['s3://b/k/a.json']);
  assert.deepEqual(jobRow('tr-1', 'tj-1', {status: 'failed', message: 'bad'}).files, []);
});
