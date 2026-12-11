import test from 'node:test';
import assert from 'node:assert/strict';
import {MAX_PAGES, classifierRows, collectPages, isoTime, jobRows, parseBody, requestFor} from '../src/comprehend-classification.mjs';

const items = 'DocumentClassifierPropertiesList';

test('the classifier list follows NextToken twice and starts without a token', async () => {
  const pages = {'': {[items]: [{DocumentClassifierArn: 'a'}], NextToken: 't1'}, t1: {[items]: [{DocumentClassifierArn: 'b'}], NextToken: 't2'}, t2: {[items]: [{DocumentClassifierArn: 'c'}]}};
  const seen = [];
  const out = await collectPages(async input => {seen.push(input); return pages[input.NextToken || ''];}, items);
  assert.deepEqual(out.rows.map(r => r.DocumentClassifierArn), ['a', 'b', 'c']);
  assert.deepEqual(seen, [{}, {NextToken: 't1'}, {NextToken: 't2'}]);
  assert.equal(out.complete, true);
});

test('an empty body is an empty complete list and a repeated token stops the walk', async () => {
  assert.deepEqual(await collectPages(async () => parseBody(204, ''), items), {rows: [], complete: true});
  assert.deepEqual(await collectPages(async () => parseBody(200, ''), items), {rows: [], complete: true});
  const repeated = await collectPages(async () => ({[items]: [{}], NextToken: 'same'}), items);
  assert.equal(repeated.complete, false);
  let n = 0;
  const endless = await collectPages(async () => ({[items]: [], NextToken: 'n' + n++}), items);
  assert.equal(endless.complete, false);
  assert.equal(n, MAX_PAGES);
});

test('errors carry the modeled Message and the request names the Comprehend target and Region', () => {
  assert.throws(() => parseBody(400, '{"__type":"InvalidFilterException","Message":"Specify one filter at a time."}'), /Specify one filter at a time/);
  assert.throws(() => parseBody(500, 'not json'), /HTTP 500/);
  const {options} = requestFor('ListDocumentClassifiers', {}, 'ap-northeast-1');
  assert.equal(options.headers['X-Amz-Target'], 'Comprehend_20171127.ListDocumentClassifiers');
  assert.equal(options.headers['X-Simulator-Region'], 'ap-northeast-1');
});

test('rows show versions, metadata, epoch timestamps and the output only for completed jobs', () => {
  const [row] = classifierRows([{DocumentClassifierArn: 'arn:aws:comprehend:us-east-1:000000000000:document-classifier/tickets/version/v1', Status: 'TRAINED', LanguageCode: 'en',
    SubmitTime: Date.UTC(2026, 10, 6, 12, 0, 0, 123) / 1000, ClassifierMetadata: {NumberOfLabels: 2, NumberOfTrainedDocuments: 100}}]);
  assert.deepEqual(row, {arn: 'arn:aws:comprehend:us-east-1:000000000000:document-classifier/tickets/version/v1', name: 'tickets / v1', status: 'TRAINED', language: 'en',
    labels: 2, documents: 100, submitted: '2026-11-06T12:00:00.123Z', message: ''});
  assert.equal(classifierRows([{Status: 'IN_ERROR', Message: 'denied'}])[0].labels, '');
  const jobs = jobRows([
    {JobId: 'a', JobStatus: 'COMPLETED', OutputDataConfig: {S3Uri: 's3://b/out/x/output/output.tar.gz'}},
    {JobId: 'b', JobStatus: 'FAILED', OutputDataConfig: {S3Uri: 's3://b/out/'}, Message: 'Access denied'},
  ]);
  assert.equal(jobs[0].output, 's3://b/out/x/output/output.tar.gz');
  assert.equal(jobs[1].output, '');
  assert.equal(jobs[1].message, 'Access denied');
  assert.equal(isoTime(undefined), '');
});
