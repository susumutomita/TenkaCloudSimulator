import test from 'node:test';
import assert from 'node:assert/strict';
import {buildRows, imageBuilderService, imageBuilderOperations, isTerminal, nextToken, pipelineOptions, readAnswer, versionArns} from '../src/imagebuilder-builds.mjs';

const base = 'arn:aws:imagebuilder:us-east-1:000000000000:';
const answer = (status, text) => ({ok: status < 400, status, text: async () => text});

test('the panel needs every operation it calls', () => {
  assert.equal(imageBuilderService({model: 'imagebuilder', operations: imageBuilderOperations}), true);
  assert.equal(imageBuilderService({model: 'imagebuilder', operations: imageBuilderOperations.slice(1)}), false);
  assert.equal(imageBuilderService({model: 'ecs', operations: imageBuilderOperations}), false);
  assert.equal(imageBuilderService(null), false);
});

test('only AVAILABLE, CANCELLED and FAILED are terminal', () => {
  assert.deepEqual(['PENDING', 'BUILDING', 'AVAILABLE', 'CANCELLED', 'FAILED'].map(isTerminal), [false, false, true, true, true]);
});

test('rows come from build summaries of the Region, ordered by name, version number and build', () => {
  const item = (name, version, build, status, extra = {}) => ({arn: `${base}image/${name}/${version}/${build}`, state: {status}, ...extra});
  const rows = buildRows([item('b', '1.10.0', 1, 'PENDING'), item('a', '1.2.0', 2, 'AVAILABLE', {state: {status: 'AVAILABLE', reason: 'local'}, sourcePipelineName: 'p'}),
    item('a', '1.2.0', 1, 'CANCELLED'), item('b', '1.9.0', 1, 'TESTING')], 'us-east-1');
  assert.deepEqual(rows.map(r => `${r.name}/${r.version}/${r.build}`), ['a/1.2.0/1', 'a/1.2.0/2', 'b/1.9.0/1', 'b/1.10.0/1']);
  assert.deepEqual(rows.map(r => r.terminal), [true, true, false, false]);
  assert.equal(rows[1].reason, 'local');
  assert.equal(rows[1].source, 'p');
  assert.deepEqual(buildRows([], 'us-east-1'), []);
});

test('a summary of another Region, a malformed ARN or a missing status is refused', () => {
  assert.throws(() => buildRows([{arn: `${base}image/a/1.0.0/1`, state: {status: 'PENDING'}}], 'ap-northeast-1'), /another Region/);
  assert.throws(() => buildRows([{arn: `${base}image/a/1.0.0`, state: {status: 'PENDING'}}], 'us-east-1'), /another Region/);
  assert.throws(() => buildRows([{arn: `${base}image/a/1.0.0/1`}], 'us-east-1'), /without a status/);
});

test('version lists and pipelines are checked against the Region', () => {
  assert.deepEqual(versionArns({imageVersionList: [{arn: `${base}image/a/1.0.0`}]}, 'us-east-1'), [`${base}image/a/1.0.0`]);
  assert.throws(() => versionArns({}, 'us-east-1'), /Invalid/);
  assert.throws(() => versionArns({imageVersionList: [{arn: `${base}image/a/1.0.0`}]}, 'eu-west-1'), /another Region/);
  assert.deepEqual(pipelineOptions({imagePipelineList: [{arn: `${base}image-pipeline/nightly`, status: 'DISABLED'}, {arn: `${base}image-pipeline/two`}]}, 'us-east-1'),
    [{value: `${base}image-pipeline/nightly`, label: 'nightly', description: 'DISABLED'}, {value: `${base}image-pipeline/two`, label: 'two', description: ''}]);
  assert.throws(() => pipelineOptions({}, 'us-east-1'), /Invalid/);
  assert.throws(() => pipelineOptions({imagePipelineList: [{arn: 'nope'}]}, 'us-east-1'), /another Region/);
});

test('an answer without a body is empty, and an error is shown as reported', async () => {
  assert.deepEqual(await readAnswer(answer(204, '')), {});
  assert.deepEqual(await readAnswer(answer(200, '  ')), {});
  assert.deepEqual(await readAnswer(answer(200, '{"a":1}')), {a: 1});
  await assert.rejects(readAnswer(answer(400, '{"message":"The image is still being created."}')), /still being created/);
  await assert.rejects(readAnswer(answer(500, '')), /HTTP 500/);
  await assert.rejects(readAnswer(answer(200, '[1]')), /unreadable/);
  await assert.rejects(readAnswer(answer(200, 'not json')), /unreadable/);
});

test('each page token is followed once', () => {
  const seen = new Set();
  assert.equal(nextToken({}, seen), '');
  assert.equal(nextToken({nextToken: 'a'}, seen), 'a');
  assert.throws(() => nextToken({nextToken: 'a'}, seen), /Invalid/);
  assert.throws(() => nextToken({nextToken: ''}, seen), /Invalid/);
  assert.throws(() => nextToken({nextToken: 5}, seen), /Invalid/);
});
