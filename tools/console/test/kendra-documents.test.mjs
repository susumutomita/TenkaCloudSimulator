import test from 'node:test';
import assert from 'node:assert/strict';
import {documentInput, documentStatus, highlightParts, kendraCall, latestOnly, resultRows, utf8Base64} from '../src/kendra-documents.mjs';

const index = '0b6f6d3e-2f7a-4c1e-9d3b-5a1c2e3f4a5b';

function answering(status, text) {
  const calls = [];
  const request = async (path, options) => {
    calls.push({path, options});
    return {ok: status >= 200 && status < 300, status, text: async () => text};
  };
  return {request, calls};
}

test('a call names the operation, the Region and the selected index', async () => {
  const {request, calls} = answering(200, '{"QueryId":"q","ResultItems":[]}');
  const out = await kendraCall(request, 'ap-northeast-1', index, 'Query', {QueryText: 'vpn', IndexId: 'other'});
  assert.deepEqual(out, {QueryId: 'q', ResultItems: []});
  assert.equal(calls[0].path, '/');
  assert.deepEqual(calls[0].options.headers, {'Content-Type': 'application/x-amz-json-1.1',
    'X-Simulator-Region': 'ap-northeast-1', 'X-Amz-Target': 'AWSKendraFrontendService.Query'});
  assert.deepEqual(JSON.parse(calls[0].options.body), {QueryText: 'vpn', IndexId: index});
});

test('an empty 200 body is an empty output and an error carries the service message', async () => {
  assert.deepEqual(await kendraCall(answering(200, '').request, 'us-east-1', index, 'BatchDeleteDocument', {DocumentIdList: ['a']}), {});
  await assert.rejects(kendraCall(answering(400, '{"__type":"ValidationException","Message":"ContentType PLAIN_TEXT"}').request, 'us-east-1', index, 'BatchPutDocument', {}),
    /ContentType PLAIN_TEXT/);
  await assert.rejects(kendraCall(answering(400, '{"__type":"AccessDeniedException"}').request, 'us-east-1', index, 'Query', {}), /AccessDeniedException/);
  await assert.rejects(kendraCall(answering(200, '{}').request, 'us-east-1', index, 'DeleteIndex', {}), /Unknown Kendra/);
});

test('documents are sent as the base64 of their UTF-8 bytes', () => {
  assert.equal(utf8Base64('VPN é 日本'), Buffer.from('VPN é 日本', 'utf8').toString('base64'));
  assert.deepEqual(documentInput('a', '', 'text'), {Documents: [{Id: 'a', ContentType: 'PLAIN_TEXT', Blob: 'dGV4dA=='}]});
  assert.equal(documentInput('a', 'Title', 'text').Documents[0].Title, 'Title');
});

test('highlights split text by code point offsets and skip invalid ranges', () => {
  const parts = highlightParts({Text: '日本 VPN client', Highlights: [{BeginOffset: 7, EndOffset: 13}, {BeginOffset: 3, EndOffset: 6}, {BeginOffset: 5, EndOffset: 9}, {BeginOffset: 12, EndOffset: 40}]});
  assert.deepEqual(parts, [{text: '日本 ', marked: false}, {text: 'VPN', marked: true}, {text: ' ', marked: false}, {text: 'client', marked: true}]);
  assert.deepEqual(highlightParts(undefined), []);
});

test('Query and Retrieve results become rows and malformed results are refused', () => {
  const query = {ResultItems: [{Id: 'q-1', DocumentId: 'vpn', DocumentTitle: {Text: 'VPN'}, DocumentExcerpt: {Text: 'VPN client', Highlights: []}}, {Id: 'q-2', DocumentId: 'bare', DocumentExcerpt: {Text: 'x'}}]};
  assert.deepEqual(resultRows(query, false).map(r => [r.documentId, r.title, r.excerpt.Text]), [['vpn', 'VPN', 'VPN client'], ['bare', '', 'x']]);
  const retrieve = {ResultItems: [{Id: 'r-1', DocumentId: 'leave', DocumentTitle: 'Leave', Content: 'Annual leave'}]};
  assert.deepEqual(resultRows(retrieve, true), [{id: 'r-1', documentId: 'leave', title: 'Leave', excerpt: {Text: 'Annual leave', Highlights: []}}]);
  assert.throws(() => resultRows({}, false), /Invalid Kendra search response/);
  assert.throws(() => resultRows({ResultItems: [{Id: 'x'}]}, false), /Invalid Kendra search result/);
});

test('a status answer must name the asked document', () => {
  assert.equal(documentStatus({DocumentStatusList: [{DocumentId: 'a', DocumentStatus: 'NOT_FOUND'}]}, 'a'), 'NOT_FOUND');
  assert.throws(() => documentStatus({DocumentStatusList: [{DocumentId: 'b', DocumentStatus: 'INDEXED'}]}, 'a'), /Invalid Kendra document status/);
});

test('an older search that resolves last does not replace the newer results', async () => {
  const gate = latestOnly();
  const shown = [];
  let releaseOld;
  const old = new Promise(resolve => { releaseOld = resolve; });
  const first = gate.begin();
  const pendingOld = old.then(rows => { if (first()) shown.push(rows); });
  const second = gate.begin();
  await Promise.resolve('new').then(rows => { if (second()) shown.push(rows); });
  releaseOld('old');
  await pendingOld;
  assert.deepEqual(shown, ['new']);
});
