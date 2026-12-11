import test from 'node:test';
import assert from 'node:assert/strict';
import {call, groupBody, importBody, listAll, loaded, parseBody, select, statisticRows} from '../src/forecast-imports.mjs';

const response = (status, body) => ({status, ok: status >= 200 && status < 300, text: async () => body});

test('an empty body is an empty object and a refused call keeps its message', async () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody(' {"a":1} '), {a: 1});
  const seen = [];
  const request = async (path, init) => { seen.push(init); return response(400, '{"__type":"InvalidInputException","Message":"bad"}'); };
  await assert.rejects(call(request, 'us-east-1', 'DescribeDatasetImportJob', {}), /bad/);
  assert.equal(seen[0].headers['X-Amz-Target'], 'AmazonForecast.DescribeDatasetImportJob');
  assert.equal(seen[0].headers['X-Simulator-Region'], 'us-east-1');
  assert.deepEqual(await call(async () => response(200, ''), 'us-east-1', 'DeleteDatasetImportJob', {}), {});
});

test('lists are followed through two tokens: the first request is tokenless and each token goes to the next', async () => {
  const pages = {undefined: {DatasetImportJobs: [{n: 1}], NextToken: 't1'}, t1: {DatasetImportJobs: [{n: 2}], NextToken: 't2'}, t2: {DatasetImportJobs: [{n: 3}]}};
  const sent = [];
  const request = async (path, init) => { const body = JSON.parse(init.body); sent.push(body.NextToken); return response(200, JSON.stringify(pages[body.NextToken])); };
  const items = await listAll(request, 'us-east-1', 'ListDatasetImportJobs', 'DatasetImportJobs');
  assert.deepEqual(items.map(i => i.n), [1, 2, 3]);
  assert.deepEqual(sent, [undefined, 't1', 't2']);
  await assert.rejects(listAll(async () => response(200, '{"DatasetImportJobs":[],"NextToken":"x"}'), 'us-east-1', 'ListDatasets', 'Datasets'), /did not end/);
});

test('the import form builds the request or names the first problem', () => {
  const form = {name: 'daily', dataset: 'arn:aws:forecast:us-east-1:000000000000:dataset/sales', path: 's3://data/sales.csv', role: 'arn:aws:iam::000000000000:role/forecast', mode: 'INCREMENTAL', timestampFormat: 'yyyy-MM-dd'};
  assert.deepEqual(importBody(form).body, {DatasetImportJobName: 'daily', DatasetArn: form.dataset, DataSource: {S3Config: {Path: form.path, RoleArn: form.role}}, ImportMode: 'INCREMENTAL', TimestampFormat: 'yyyy-MM-dd'});
  assert.equal(importBody({...form, mode: '', timestampFormat: ''}).body.ImportMode, 'FULL');
  assert.equal(importBody({...form, timestampFormat: ''}).body.TimestampFormat, undefined);
  assert.match(importBody({...form, name: '1x'}).error, /job name/);
  assert.match(importBody({...form, dataset: ''}).error, /dataset/);
  assert.match(importBody({...form, path: 's3://data/'}).error, /one object/);
  assert.match(importBody({...form, role: 'arn:aws:iam::000000000000:user/x'}).error, /role/);
});

test('field statistics become rows sorted by field', () => {
  const rows = statisticRows({value: {Count: 3, CountDistinct: 3, CountNull: 1, CountNan: 0, Min: '1', Max: '5', Avg: 3, Stddev: 1.6}, item_id: {Count: 4, CountDistinct: 2, CountNull: 0, CountNan: 0}});
  assert.deepEqual(rows.map(r => r.field), ['item_id', 'value']);
  assert.equal(rows[0].min, '');
  assert.equal(rows[1].max, '5');
  assert.deepEqual(statisticRows(undefined), []);
});

test('a late answer for the previously selected job or group is dropped and never written', () => {
  let state = select('arn:old');
  state = select('arn:new');
  state = loaded(state, 'arn:old', {DatasetArns: ['arn:d1']}, null);
  assert.deepEqual(state, select('arn:new'));
  assert.equal(groupBody(state, new Set(['arn:d1'])), null);
  state = loaded(state, 'arn:new', {DatasetArns: []}, null);
  assert.deepEqual(groupBody(state, new Set(['arn:d2'])), {DatasetGroupArn: 'arn:new', DatasetArns: ['arn:d2']});
  assert.deepEqual(loaded(state, 'arn:old', null, 'denied'), state);
  const failed = loaded(state, 'arn:new', null, 'IAM evaluation: explicit-deny');
  assert.equal(failed.error, 'IAM evaluation: explicit-deny');
  assert.equal(groupBody(failed, new Set()), null);
  assert.equal(groupBody(select(''), new Set()), null);
});
