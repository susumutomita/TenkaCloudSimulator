import assert from 'node:assert/strict';
import {test} from 'node:test';
import {dataExchangeAvailable, dataExchangeCall, dataExchangeOperations, exportJob, importJob, listAssets, listJobs, runJob} from '../src/dataexchange-assets.mjs';

const region = 'us-east-1';
const id = n => String(n).padStart(32, 'a');
const ids = {dataSet: id(1), revision: id(2)};

function server(...answers) {
  const calls = [];
  const request = async (path, options) => {
    calls.push({path, ...options});
    const answer = answers.shift();
    if (!answer) throw Error('unexpected request ' + path);
    const text = answer.text ?? (answer.body === undefined ? '' : JSON.stringify(answer.body));
    return {ok: (answer.status || 200) < 400, status: answer.status || 200, text: async () => text};
  };
  return {request, calls};
}
const asset = (n, name) => ({Id: id(n), Name: name, AssetDetails: {S3SnapshotAsset: {Size: 4}}});
const job = (n, State, extra = {}) => ({Id: id(n), State, Type: 'IMPORT_ASSETS_FROM_S3', CreatedAt: '2026-11-06T12:00:00.000Z', ...extra});

test('the panel needs every asset and job operation bound on the Data Exchange model', () => {
  const service = {model: 'dataexchange', operations: [...dataExchangeOperations, 'GetJob']};
  assert.equal(dataExchangeAvailable(service), true);
  for (const operation of dataExchangeOperations)
    assert.equal(dataExchangeAvailable({...service, operations: service.operations.filter(name => name !== operation)}), false, operation);
  assert.equal(dataExchangeAvailable({...service, model: 's3'}), false);
});

test('asset and job lists follow every NextToken and keep the API order', async () => {
  const {request, calls} = server({body: {Assets: [asset(3, 'b')], NextToken: 'one'}}, {body: {Assets: [asset(4, 'a')]}},
    {body: {Jobs: [job(5, 'COMPLETED')], NextToken: 'two'}}, {body: {Jobs: [job(6, 'ERROR', {Errors: [{Code: 'ACCESS_DENIED_EXCEPTION', Message: 'no'}]})]}});
  const assets = await listAssets(request, region, ids);
  assert.deepEqual(assets.map(a => a.name), ['b', 'a']);
  assert.equal(calls[1].path, '/v1/data-sets/' + ids.dataSet + '/revisions/' + ids.revision + '/assets?nextToken=one');
  const jobs = await listJobs(request, region, ids);
  assert.deepEqual(jobs.map(j => j.state), ['COMPLETED', 'ERROR']);
  assert.equal(jobs[1].errors[0], 'ACCESS_DENIED_EXCEPTION: no');
  assert.ok(calls[2].path.startsWith('/v1/jobs?dataSetId=' + ids.dataSet + '&revisionId=' + ids.revision));
  assert.equal(calls[3].path.endsWith('nextToken=two'), true);
  assert.equal(calls[0].headers['X-Simulator-Service'], 'dataexchange');
});

test('a repeated token, a non-list body and a bad row are refused', async () => {
  await assert.rejects(listAssets(server({body: {Assets: [asset(3, 'b')], NextToken: 'x'}}, {body: {Assets: [asset(4, 'a')], NextToken: 'x'}}).request, region, ids), /page token/);
  await assert.rejects(listAssets(server({body: {Assets: 'nope'}}).request, region, ids), /Invalid Data Exchange list/);
  await assert.rejects(listAssets(server({body: {Assets: [{Id: 'short', Name: 'x'}]}}).request, region, ids), /Invalid Data Exchange asset/);
  await assert.rejects(listJobs(server({body: {Jobs: [job(5, 'RUNNING')]}}).request, region, ids), /Invalid Data Exchange job/);
});

test('an empty 202 or 204 answer is a success and an error shows the service message', async () => {
  const {request} = server({status: 204}, {status: 202, text: ''}, {status: 404, body: {Message: 'The asset does not exist in this Region.'}}, {status: 500, text: 'plain'}, {text: '[]'});
  assert.deepEqual(await dataExchangeCall(request, region, 'DELETE', '/v1/x'), {});
  assert.deepEqual(await dataExchangeCall(request, region, 'PATCH', '/v1/x'), {});
  await assert.rejects(dataExchangeCall(request, region, 'GET', '/v1/x'), /does not exist in this Region/);
  await assert.rejects(dataExchangeCall(request, region, 'GET', '/v1/x'), /HTTP 500/);
  await assert.rejects(dataExchangeCall(request, region, 'GET', '/v1/x'), /Invalid Data Exchange response/);
});

test('import and export bodies match the SDK shape and runJob creates, starts and reads the job', async () => {
  assert.deepEqual(importJob(ids, 'src', 'k').Details.ImportAssetsFromS3.AssetSources, [{Bucket: 'src', Key: 'k'}]);
  assert.deepEqual(exportJob(ids, id(3), 'dst', '').Details.ExportAssetsToS3.AssetDestinations, [{AssetId: id(3), Bucket: 'dst'}]);
  assert.equal(exportJob(ids, id(3), 'dst', 'out').Details.ExportAssetsToS3.AssetDestinations[0].Key, 'out');
  const {request, calls} = server({status: 201, body: job(7, 'WAITING')}, {status: 202}, {body: job(7, 'COMPLETED')});
  const done = await runJob(request, region, importJob(ids, 'src', 'k'));
  assert.equal(done.state, 'COMPLETED');
  assert.deepEqual(calls.map(c => c.method), ['POST', 'PATCH', 'GET']);
  assert.equal(JSON.parse(calls[0].body).Type, 'IMPORT_ASSETS_FROM_S3');
});
