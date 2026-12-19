import test from 'node:test';
import assert from 'node:assert/strict';
import {datastoreOptions, imageSetRows, maxPages, medicalImagingOperations, medicalImagingService, nextToken, pages, readAnswer} from '../src/medicalimaging-imagesets.mjs';

const id = c => c.repeat(32);
const arn = (region, store) => `arn:aws:medical-imaging:${region}:000000000000:datastore/${store}`;
const answer = (status, text) => ({ok: status < 400, status, text: async () => text});

test('the panel needs every operation it calls', () => {
  assert.equal(medicalImagingService({model: 'medical-imaging', operations: medicalImagingOperations}), true);
  assert.equal(medicalImagingService({model: 'medical-imaging', operations: medicalImagingOperations.slice(1)}), false);
  assert.equal(medicalImagingService({model: 'imagebuilder', operations: medicalImagingOperations}), false);
  assert.equal(medicalImagingService(null), false);
});

test('data store options name each data store of the Region and fall back to its ID', () => {
  const options = datastoreOptions({datastoreSummaries: [
    {datastoreId: id('a'), datastoreArn: arn('us-east-1', id('a')), datastoreName: 'scans', datastoreStatus: 'ACTIVE'},
    {datastoreId: id('b'), datastoreArn: arn('us-east-1', id('b'))}]}, 'us-east-1');
  assert.deepEqual(options, [{value: id('a'), label: 'scans', description: 'ACTIVE'}, {value: id('b'), label: id('b'), description: ''}]);
  assert.deepEqual(datastoreOptions({datastoreSummaries: []}, 'us-east-1'), []);
});

test('a data store of another Region, a mismatched ID or a missing list is refused', () => {
  assert.throws(() => datastoreOptions({datastoreSummaries: [{datastoreId: id('a'), datastoreArn: arn('us-west-2', id('a'))}]}, 'us-east-1'), /another Region/);
  assert.throws(() => datastoreOptions({datastoreSummaries: [{datastoreId: id('b'), datastoreArn: arn('us-east-1', id('a'))}]}, 'us-east-1'), /another Region/);
  assert.throws(() => datastoreOptions({datastoreSummaries: [{datastoreId: 'x', datastoreArn: 'arn:aws:s3:::x'}]}, 'us-east-1'), /another Region/);
  assert.throws(() => datastoreOptions({}, 'us-east-1'), /Invalid HealthImaging data store list/);
});

test('image set rows show the DICOM tags, version and primary flag', () => {
  const rows = imageSetRows({imageSetsMetadataSummaries: [
    {imageSetId: id('c'), version: 2, isPrimary: true, DICOMTags: {DICOMPatientId: 'P1', DICOMStudyInstanceUID: '1.2', DICOMSeriesInstanceUID: '1.2.3', DICOMSeriesModality: 'CT'}},
    {imageSetId: id('d'), version: 'x', DICOMTags: {DICOMPatientId: 7}}]});
  assert.deepEqual(rows, [
    {key: id('c'), id: id('c'), patient: 'P1', study: '1.2', series: '1.2.3', modality: 'CT', version: 2, primary: true},
    {key: id('d'), id: id('d'), patient: '', study: '', series: '', modality: '', version: null, primary: false}]);
  assert.throws(() => imageSetRows({imageSetsMetadataSummaries: [{imageSetId: '../x'}]}), /invalid image set ID/);
  assert.throws(() => imageSetRows({}), /Invalid HealthImaging image set list/);
});

test('answers: an empty body is an empty result and an error shows the service message', async () => {
  assert.deepEqual(await readAnswer(answer(204, '')), {});
  assert.deepEqual(await readAnswer(answer(200, '{"a":1}')), {a: 1});
  await assert.rejects(readAnswer(answer(409, '{"message":"Data store is not active."}')), /Data store is not active\./);
  await assert.rejects(readAnswer(answer(500, 'oops')), /HTTP 500/);
  await assert.rejects(readAnswer(answer(200, 'oops')), /unreadable/);
  await assert.rejects(readAnswer(answer(200, '[1]')), /unreadable/);
});

test('page tokens must be new non-empty strings', () => {
  const seen = new Set();
  assert.equal(nextToken({}, seen), '');
  assert.equal(nextToken({nextToken: null}, seen), '');
  assert.equal(nextToken({nextToken: 't1'}, seen), 't1');
  assert.throws(() => nextToken({nextToken: 't1'}, seen), /page token/);
  assert.throws(() => nextToken({nextToken: ''}, seen), /page token/);
  assert.throws(() => nextToken({nextToken: 5}, seen), /page token/);
});

test('pages follows each token once and stops at the bound', async () => {
  const asked = [];
  const items = await pages(async token => {asked.push(token); return token === '' ? {items: [1], nextToken: 'n'} : {items: [2]};}, output => output.items);
  assert.deepEqual(asked, ['', 'n']);
  assert.deepEqual(items, [1, 2]);
  let count = 0;
  await assert.rejects(pages(async () => ({items: [], nextToken: 't' + count++}), output => output.items), /more pages/);
  assert.equal(count, maxPages);
});
