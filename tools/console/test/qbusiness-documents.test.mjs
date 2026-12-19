import test from 'node:test';
import assert from 'node:assert/strict';
import {Controller, call, collectPages, encodeText, parseBody, putBody, rememberToken, resultRows, searchBody, withToken} from '../src/qbusiness-documents.mjs';

const ok = body => ({ok: true, status: 200, text: async () => body === undefined ? '' : JSON.stringify(body)});
const fail = (status, body) => ({ok: false, status, text: async () => body === undefined ? '' : JSON.stringify(body)});

// deferred lets a test decide the order in which responses arrive.
function deferred() {
  let resolve;
  const promise = new Promise(r => { resolve = r; });
  return {promise, resolve};
}

// fakeService answers from a handler keyed by "METHOD path" and records calls.
function fakeService(handler) {
  const calls = [];
  const request = async (path, options) => {
    calls.push({path, method: options.method, body: options.body ? JSON.parse(options.body) : undefined, headers: options.headers, signal: options.signal});
    return handler(options.method + ' ' + path, options);
  };
  return {request, calls};
}

const flush = () => new Promise(r => setTimeout(r, 0));

test('parseBody treats an empty body, such as a 204, as an empty object', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody(' \n'), {});
  assert.deepEqual(parseBody('{"a":1}'), {a: 1});
});

test('call sends the service and Region headers and reports API errors, including an empty error body', async () => {
  const {request, calls} = fakeService(key => key.startsWith('GET') ? ok() : fail(400, {message: 'bad document'}));
  assert.deepEqual(await call(request, 'ap-northeast-1', 'GET', '/applications'), {});
  assert.equal(calls[0].headers['X-Simulator-Service'], 'qbusiness');
  assert.equal(calls[0].headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.equal(calls[0].headers['Content-Type'], undefined);
  await assert.rejects(call(request, 'us-east-1', 'POST', '/x', {a: 1}), /bad document/);
  assert.equal(calls[1].headers['Content-Type'], 'application/json');
  const empty = fakeService(() => fail(404));
  await assert.rejects(call(empty.request, 'us-east-1', 'GET', '/x'), /HTTP 404/);
});

test('collectPages follows two next tokens and refuses a repeated token', async () => {
  const pages = {undefined: {applications: [{applicationId: 'a'}], nextToken: 't1'}, t1: {applications: [{applicationId: 'b'}], nextToken: 't2'}, t2: {applications: [{applicationId: 'c'}]}};
  const asked = [];
  const items = await collectPages(async token => { asked.push(token); return pages[token]; }, 'applications');
  assert.deepEqual(items.map(a => a.applicationId), ['a', 'b', 'c']);
  assert.deepEqual(asked, [undefined, 't1', 't2']);
  await assert.rejects(collectPages(async () => ({applications: [], nextToken: 'x'}), 'applications'), /repeated/);
  assert.equal(withToken('/applications', undefined), '/applications');
  assert.equal(withToken('/p', 'a b', 25), '/p?maxResults=25&nextToken=a%20b');
});

test('rememberToken keeps the first page tokenless and stores each next token at the next index', () => {
  let tokens = rememberToken([undefined], 0, 'n1');
  assert.deepEqual(tokens, [undefined, 'n1']);
  tokens = rememberToken(tokens, 1, 'n2');
  assert.deepEqual(tokens, [undefined, 'n1', 'n2']);
  assert.deepEqual(rememberToken(tokens, 0, 'other'), [undefined, 'other']);
  assert.deepEqual(rememberToken(tokens, 2, undefined), [undefined, 'n1', 'n2']);
});

test('putBody encodes UTF-8 text and refuses what the simulator refuses', () => {
  assert.equal(encodeText('東京'), '5p2x5Lqs');
  const built = putBody({id: ' doc-1 ', title: ' Handbook ', contentType: 'MD', text: '# 東京', uri: 'https://intranet.example.com/a'});
  assert.deepEqual(built.body, {documents: [{id: 'doc-1', title: 'Handbook', contentType: 'MD', content: {blob: encodeText('# 東京')},
    attributes: [{name: '_source_uri', value: {stringValue: 'https://intranet.example.com/a'}}]}]});
  assert.deepEqual(putBody({id: 'a', contentType: 'PLAIN_TEXT', text: 'x', title: ' ', uri: ''}).body.documents[0], {id: 'a', contentType: 'PLAIN_TEXT', content: {blob: 'eA=='}});
  assert.equal(putBody({id: ' ', contentType: 'PLAIN_TEXT'}).error, 'documentId');
  assert.equal(putBody({id: 'a', contentType: 'PDF'}).error, 'contentType');
  assert.equal(putBody({id: 'a', contentType: 'CSV', uri: 'intranet/a'}).error, 'uri');
  assert.equal(putBody({id: 'a', contentType: 'CSV', uri: 'https://a b'}).error, 'uri');
});

test('search requests and result rows carry the source of each passage', () => {
  assert.deepEqual(searchBody('r1', 'hotel'), {queryText: 'hotel', contentSource: {retriever: {retrieverId: 'r1'}}, maxResults: 10});
  assert.equal(searchBody('r1', 'hotel', 'tok').nextToken, 'tok');
  assert.deepEqual(resultRows([{content: 'c', documentId: 'd', documentTitle: 'T', documentUri: 'file:///a'}, {documentId: 'd'}]), [
    {key: '0:d', documentId: 'd', title: 'T', uri: 'file:///a', content: 'c'}, {key: '1:d', documentId: 'd', title: '', uri: '', content: ''}]);
  assert.deepEqual(resultRows(undefined), []);
});

test('the controller lists every application page, then indexes and retrievers of the chosen one', async () => {
  const {request, calls} = fakeService(key => ({
    'GET /applications': ok({applications: [{applicationId: 'a1', displayName: 'One'}], nextToken: 'p2'}),
    'GET /applications?nextToken=p2': ok({applications: [{applicationId: 'a2'}]}),
    'GET /applications/a2/indices': ok({indices: [{indexId: 'i1'}]}),
    'GET /applications/a2/retrievers': fail(403, {message: 'denied retrievers'}),
  })[key]);
  const c = new Controller(request, 'us-east-1', () => {});
  await c.loadApps();
  assert.deepEqual(c.state.apps.items.map(a => a.applicationId), ['a1', 'a2']);
  await c.selectApp('a2');
  assert.deepEqual(c.state.indexes.items, [{indexId: 'i1'}]);
  assert.equal(c.state.indexes.error, null);
  assert.equal(c.state.retrievers.error, 'denied retrievers');
  assert.equal(calls.length, 4);
});

test('documents page forward twice and back with the stored tokens', async () => {
  const pages = {
    'GET /applications/a/index/i/documents?maxResults=25': ok({documentDetailList: [{documentId: 'd1'}], nextToken: 'n1'}),
    'GET /applications/a/index/i/documents?maxResults=25&nextToken=n1': ok({documentDetailList: [{documentId: 'd2'}], nextToken: 'n2'}),
    'GET /applications/a/index/i/documents?maxResults=25&nextToken=n2': ok({documentDetailList: [{documentId: 'd3'}]}),
  };
  const {request, calls} = fakeService(key => pages[key] || ok({indices: [], retrievers: []}));
  const c = new Controller(request, 'us-east-1', () => {});
  await c.selectApp('a');
  await c.selectIndex('i');
  assert.deepEqual(c.state.docs.items, [{documentId: 'd1'}]);
  assert.equal(c.state.docs.hasNext, true);
  await c.loadDocuments(1);
  assert.deepEqual(c.state.docs.items, [{documentId: 'd2'}]);
  await c.loadDocuments(2);
  assert.deepEqual(c.state.docs.items, [{documentId: 'd3'}]);
  assert.equal(c.state.docs.hasNext, false);
  assert.deepEqual(c.state.docs.tokens, [undefined, 'n1', 'n2']);
  await c.loadDocuments(1);
  assert.equal(calls.at(-1).path, '/applications/a/index/i/documents?maxResults=25&nextToken=n1');
});

test('a document list for an earlier index that resolves last is dropped and aborted', async () => {
  const first = deferred();
  const {request, calls} = fakeService(key => {
    if (key.includes('/index/old/')) return first.promise;
    if (key.includes('/index/new/')) return ok({documentDetailList: [{documentId: 'new-doc'}]});
    return ok({indices: [], retrievers: []});
  });
  const c = new Controller(request, 'us-east-1', () => {});
  await c.selectApp('a');
  const pendingOld = c.selectIndex('old');
  await flush();
  await c.selectIndex('new');
  first.resolve(ok({documentDetailList: [{documentId: 'old-doc'}]}));
  await pendingOld;
  assert.equal(c.state.indexId, 'new');
  assert.deepEqual(c.state.docs.items, [{documentId: 'new-doc'}]);
  assert.equal(calls.find(call => call.path.includes('/index/old/')).signal.aborted, true);
});

test('a failure for an earlier index that arrives last neither shows nor hides the current list', async () => {
  const first = deferred();
  const {request} = fakeService(key => {
    if (key.includes('/index/old/')) return first.promise;
    if (key.includes('/index/new/')) return ok({documentDetailList: [{documentId: 'n'}]});
    return ok({});
  });
  const c = new Controller(request, 'us-east-1', () => {});
  await c.selectApp('a');
  const pending = c.selectIndex('old');
  await flush();
  await c.selectIndex('new');
  first.resolve(fail(500, {message: 'old failure'}));
  await pending;
  assert.equal(c.state.docs.error, null);
  assert.deepEqual(c.state.docs.items, [{documentId: 'n'}]);
});

test('indexes of an earlier application that resolve last do not replace the current ones', async () => {
  const slow = deferred();
  const {request} = fakeService(key => {
    if (key === 'GET /applications/a1/indices') return slow.promise;
    if (key === 'GET /applications/a2/indices') return ok({indices: [{indexId: 'i2'}]});
    return ok({retrievers: []});
  });
  const c = new Controller(request, 'us-east-1', () => {});
  const pending = c.selectApp('a1');
  await flush();
  await c.selectApp('a2');
  slow.resolve(ok({indices: [{indexId: 'i1'}]}));
  await pending;
  assert.equal(c.state.appId, 'a2');
  assert.deepEqual(c.state.indexes.items, [{indexId: 'i2'}]);
});

test('changing the application clears the index, documents, search results and write feedback', async () => {
  const {request} = fakeService(key => key.includes('/documents') && key.startsWith('GET') ? ok({documentDetailList: [{documentId: 'd'}]})
    : key.includes('relevant-content') ? ok({relevantContent: [{documentId: 'd', content: 'c'}]}) : ok({indices: [], retrievers: []}));
  const c = new Controller(request, 'us-east-1', () => {});
  await c.selectApp('a1');
  await c.selectIndex('i1');
  c.selectRetriever('r1');
  await c.search('hotel');
  assert.equal(c.state.search.items.length, 1);
  await c.selectApp('a2');
  assert.equal(c.state.indexId, '');
  assert.equal(c.state.retrieverId, '');
  assert.deepEqual(c.state.docs.items, []);
  assert.deepEqual(c.state.search.items, []);
  assert.equal(c.state.write.message, null);
});

test('a write sends the selection it was started for and its result is dropped after the selection changed', async () => {
  const slow = deferred();
  const {request, calls} = fakeService(key => {
    if (key === 'POST /applications/a/indices/i1/documents') return slow.promise;
    return key.includes('/documents') ? ok({documentDetailList: []}) : ok({indices: [], retrievers: []});
  });
  const c = new Controller(request, 'us-east-1', () => {});
  await c.selectApp('a');
  await c.selectIndex('i1');
  const pending = c.putDocument({id: 'd', contentType: 'PLAIN_TEXT', text: 'x'}, 'done');
  await flush();
  assert.equal(c.state.write.busy, true);
  await c.selectIndex('i2');
  slow.resolve(ok({failedDocuments: []}));
  assert.equal(await pending, false);
  assert.equal(c.state.indexId, 'i2');
  assert.equal(c.state.write.message, null);
  const post = calls.find(call => call.method === 'POST');
  assert.equal(post.path, '/applications/a/indices/i1/documents');
  assert.deepEqual(post.body.documents[0].id, 'd');
});

test('put and delete report success, failed documents and errors in the write section only, then reload page one', async () => {
  let failed = [];
  const {request, calls} = fakeService(key => {
    if (key === 'POST /applications/a/indices/i/documents') return fail(400, {message: 'contentType refused'});
    if (key === 'POST /applications/a/indices/i/documents/delete') return ok({failedDocuments: failed});
    return key.includes('/documents') ? ok({documentDetailList: [{documentId: 'd'}]}) : ok({});
  });
  const c = new Controller(request, 'us-east-1', () => {});
  await c.selectApp('a');
  await c.selectIndex('i');
  assert.equal(await c.putDocument({id: 'd', contentType: 'PLAIN_TEXT', text: 'x'}, 'done'), false);
  assert.equal(c.state.write.error, 'contentType refused');
  assert.equal(c.state.docs.error, null);
  assert.equal(await c.putDocument({id: '', contentType: 'PLAIN_TEXT'}, 'done'), false);
  assert.equal(c.state.write.error, 'documentId');
  assert.equal(await c.deleteDocument('d', 'deleted'), true);
  assert.equal(c.state.write.message, 'deleted');
  assert.equal(calls.at(-1).path, '/applications/a/index/i/documents?maxResults=25');
  failed = [{id: 'zzz', error: {errorCode: 'ResourceNotFound', errorMessage: 'The document is not in the index.'}}];
  assert.equal(await c.deleteDocument('zzz', 'deleted'), false);
  assert.equal(c.state.write.error, 'zzz: The document is not in the index.');
  assert.equal(c.state.write.message, null);
});

test('search pages forward twice and a search for an earlier retriever that resolves last is dropped', async () => {
  const pages = [
    {relevantContent: [{documentId: 'a', content: '1'}], nextToken: 's1'},
    {relevantContent: [{documentId: 'b', content: '2'}], nextToken: 's2'},
    {relevantContent: [{documentId: 'c', content: '3'}]},
  ];
  const slow = deferred();
  const {request, calls} = fakeService((key, options) => {
    if (!key.includes('relevant-content')) return ok({});
    const body = JSON.parse(options.body);
    if (body.contentSource.retriever.retrieverId === 'old') return slow.promise;
    return ok(pages[{undefined: 0, s1: 1, s2: 2}[body.nextToken]]);
  });
  const c = new Controller(request, 'us-east-1', () => {});
  await c.selectApp('app');
  c.selectRetriever('r');
  await c.search('hotel');
  await c.search('hotel', 1);
  await c.search('hotel', 2);
  assert.deepEqual(c.state.search.items.map(r => r.documentId), ['c']);
  assert.equal(c.state.search.hasNext, false);
  assert.deepEqual(calls.filter(call => call.path.endsWith('relevant-content')).map(call => call.body.nextToken), [undefined, 's1', 's2']);
  c.selectRetriever('old');
  const pending = c.search('hotel');
  await flush();
  c.selectRetriever('r');
  slow.resolve(ok({relevantContent: [{documentId: 'stale'}]}));
  await pending;
  assert.deepEqual(c.state.search.items, []);
  assert.equal(c.state.search.error, null);
});

test('a search failure stays in the search section and does not hide a document list failure', async () => {
  const {request} = fakeService(key => key.includes('relevant-content') ? fail(404, {message: 'retriever missing'})
    : key.includes('/documents') ? fail(403, {message: 'list denied'}) : ok({}));
  const c = new Controller(request, 'us-east-1', () => {});
  await c.selectApp('a');
  await c.selectIndex('i');
  c.selectRetriever('r');
  await c.search('x');
  assert.equal(c.state.search.error, 'retriever missing');
  assert.equal(c.state.docs.error, 'list denied');
});

test('dispose aborts every request in flight', async () => {
  const never = deferred();
  const {request, calls} = fakeService(() => never.promise);
  const c = new Controller(request, 'us-east-1', () => {});
  c.loadApps();
  await flush();
  c.dispose();
  assert.equal(calls[0].signal.aborted, true);
});
