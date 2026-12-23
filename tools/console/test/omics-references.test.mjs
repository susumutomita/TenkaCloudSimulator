import test from 'node:test';
import assert from 'node:assert/strict';
import {canStart, collectPages, detailResult, errorText, failureAnswer, listAll, listsResult, parseBody, paths, regionSession, selectReference, selectStore, sourceRows, startBody} from '../src/omics-references.mjs';

test('empty bodies parse and refusals keep the service message', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody('{"id":"1"}'), {id: '1'});
  assert.equal(errorText(409, {message: 'holds references'}), 'holds references');
  assert.equal(errorText(500, {}), 'HTTP 500');
  assert.deepEqual(failureAnswer(Error('416: no part')), {status: 416, ok: false, body: {message: 'no part'}});
  assert.throws(() => failureAnswer(Error('network down')), /network down/);
});

test('paths follow the official routes and escape identifiers', () => {
  assert.equal(paths.stores(), '/referencestores');
  assert.equal(paths.references('123', 'a b'), '/referencestore/123/references?nextToken=a%20b');
  assert.equal(paths.jobs('123'), '/referencestore/123/importjobs');
  assert.equal(paths.job('123', '456'), '/referencestore/123/importjob/456');
  assert.equal(paths.index('123', '9/9'), '/referencestore/123/reference/9%2F9?partNumber=1&file=INDEX');
  assert.equal(paths.metadata('123', '9'), '/referencestore/123/reference/9/metadata');
});

test('every page is read: the first without a token, then each returned token', async () => {
  const pages = {undefined: {references: [{id: '1'}], nextToken: 'a'}, a: {references: [{id: '2'}], nextToken: 'b'}, b: {references: [{id: '3'}]}};
  const asked = [];
  const items = await collectPages(async token => { asked.push(token); return pages[token]; }, 'references');
  assert.deepEqual(items.map(i => i.id), ['1', '2', '3']);
  assert.deepEqual(asked, [undefined, 'a', 'b']);
  await assert.rejects(collectPages(async () => ({references: [], nextToken: 'x'}), 'references'), /repeated/);
});

test('listAll posts an empty filter with the routing headers and reports refusals', async () => {
  const seen = [];
  const request = async (path, init) => {
    seen.push([path, init.method, init.body, init.headers['X-Simulator-Service'], init.headers['X-Simulator-Region']]);
    return {text: async () => JSON.stringify(path.includes('nextToken') ? {referenceStores: [{id: '2'}]} : {referenceStores: [{id: '1'}], nextToken: 't'})};
  };
  const items = await listAll(request, 'us-west-2', undefined, paths.stores, 'referenceStores');
  assert.deepEqual(items.map(s => s.id), ['1', '2']);
  assert.deepEqual(seen, [['/referencestores', 'POST', '{}', 'omics', 'us-west-2'], ['/referencestores?nextToken=t', 'POST', '{}', 'omics', 'us-west-2']]);
  await assert.rejects(listAll(async () => { throw Error('403: denied'); }, 'us-east-1', undefined, paths.stores, 'referenceStores'), /^Error: denied$/);
  const aborted = Object.assign(Error('stop'), {name: 'AbortError'});
  await assert.rejects(listAll(async () => { throw aborted; }, 'us-east-1', undefined, paths.stores, 'referenceStores'), error => error === aborted);
});

test('the import form sends exactly what was typed', () => {
  const form = {roleArn: ' arn:aws:iam::000000000000:role/r ', sourceFile: 's3://genomes/ref/a.fa', name: 'hg-test', description: ''};
  assert.deepEqual(startBody(form), {roleArn: 'arn:aws:iam::000000000000:role/r', sources: [{sourceFile: 's3://genomes/ref/a.fa', name: 'hg-test'}]});
  assert.deepEqual(startBody({...form, description: ' d '}).sources[0].description, 'd');
  assert.ok(canStart(form));
  assert.ok(!canStart({...form, sourceFile: 'https://x/a.fa'}));
  assert.ok(!canStart({...form, name: 'ab'}));
  assert.ok(!canStart({...form, roleArn: 'role'}));
});

test('answers for another store or reference are dropped, and sections keep their own errors', () => {
  let state = selectStore('s1');
  assert.equal(listsResult(state, 's2', {items: [{id: 'x'}], error: null}, {items: [], error: null}), state);
  state = listsResult(state, 's1', {items: [{id: 'r1'}], error: null}, {items: [], error: 'denied'});
  assert.deepEqual(state.references, [{id: 'r1'}]);
  assert.equal(state.jobsError, 'denied');
  assert.equal(state.referencesError, null);
  state = selectReference(state, 'r1');
  const second = selectReference(state, 'r2');
  // The first reference's detail resolves after the second was selected.
  assert.equal(detailResult(second, 's1', 'r1', {name: 'one'}, null), second);
  assert.equal(detailResult(second, 's0', 'r2', {name: 'two'}, null), second);
  assert.deepEqual(detailResult(second, 's1', 'r2', {name: 'two'}, null).detail, {name: 'two'});
  assert.deepEqual(detailResult(second, 's1', 'r2', null, 'gone'), {...second, detail: null, detailError: 'gone'});
  assert.deepEqual(selectStore(''), {store: '', references: [], referencesError: null, jobs: [], jobsError: null, reference: '', detail: null, detailError: null});
});

test('job sources become rows and only the latest load is current', () => {
  assert.deepEqual(sourceRows({sources: [{sourceFile: 's3://b/a.fa', name: 'a', status: 'FINISHED', referenceId: '1'}, {sourceFile: 's3://b/c.fa', name: 'c', status: 'FAILED', statusMessage: 'bad'}]}),
    [{key: '0:s3://b/a.fa', file: 's3://b/a.fa', name: 'a', status: 'FINISHED', message: '', referenceId: '1'}, {key: '1:s3://b/c.fa', file: 's3://b/c.fa', name: 'c', status: 'FAILED', message: 'bad', referenceId: ''}]);
  assert.deepEqual(sourceRows(null), []);
  const loads = regionSession();
  const first = loads.begin('us-east-1/1');
  const second = loads.begin('us-east-1/2');
  assert.ok(first.controller.signal.aborted && !loads.isCurrent(first) && loads.isCurrent(second));
  loads.end();
  assert.ok(!loads.isCurrent(second));
});
