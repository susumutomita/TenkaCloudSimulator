import assert from 'node:assert/strict';
import test from 'node:test';
import {describeDefaultDocument, getDocumentVersion, listDocumentVersions, listOwnedDocuments} from '../src/ssm-document-client.mjs';

const name = 'revision-test';
const region = 'ap-northeast-1';
const version = (n, more) => ({
  Name: name, DocumentVersion: String(n), IsDefaultVersion: n === 1, DocumentFormat: 'JSON',
  Status: 'Active', CreatedDate: 1000, ...more,
});
const page = Array.from({length: 50}, (_, index) => version(index + 1));
const signal = () => new AbortController().signal;
const ok = data => ({ok: true, json: async () => data});

test('selects the local native API and lists the saved history, but never requests content', async () => {
  const calls = [], tiedTo = signal();
  const got = await listDocumentVersions(async (path, options) => {
    assert.equal(path, '/');
    assert.equal(options.method, 'POST');
    assert.equal(options.signal, tiedTo);
    assert.equal(options.redirect, 'error');
    assert.deepEqual(options.headers, {
      'Content-Type': 'application/x-amz-json-1.1',
      'X-Amz-Target': 'AmazonSSM.ListDocumentVersions',
      'X-Simulator-Region': region,
    });
    calls.push(JSON.parse(options.body));
    return ok(calls.length === 1
      ? {DocumentVersions: page, NextToken: 'second'}
      : {DocumentVersions: [version(51)]});
  }, region, tiedTo, name);
  assert.deepEqual(calls, [{Name: name, MaxResults: 50}, {Name: name, MaxResults: 50, NextToken: 'second'}]);
  assert.equal(got.length, 51);
  assert.deepEqual(got[0], {id: '1', isDefault: true, created: 1000});
  assert.deepEqual(got.at(-1), {id: '51', isDefault: false, created: 1000});
});

test('rejects mismatched, partial, or superseded history', async () => {
  for (const response of [
    {DocumentVersions: [version(1, {Name: 'other-doc'})]},
    {DocumentVersions: [version(2)]},
    {DocumentVersions: [version(1, {IsDefaultVersion: false})]},
    {DocumentVersions: [version(1), version(2, {IsDefaultVersion: true})]},
    {DocumentVersions: [version(1)], NextToken: 'not-full'},
  ]) {
    await assert.rejects(listDocumentVersions(async () => ok(response), region, signal(), name), /Systems Manager|default/);
  }
  let calls = 0;
  await assert.rejects(listDocumentVersions(async () => {
    if (++calls === 1) return ok({DocumentVersions: page, NextToken: 'second'});
    throw Error('InvalidNextToken');
  }, region, signal(), name), /InvalidNextToken/);
  const canceled = new AbortController();
  await assert.rejects(listDocumentVersions(async () => {
    canceled.abort();
    return ok({DocumentVersions: page});
  }, region, canceled.signal, name), {name:'AbortError'});
});

test('lists only local owned definitions and verifies explicitly requested content', async () => {
  const owned = await listOwnedDocuments(async (_, request) => {
    assert.equal(request.headers['X-Amz-Target'], 'AmazonSSM.ListDocuments');
    return ok({DocumentIdentifiers: [{Name: name, Owner: '000000000000', DocumentType: 'Command', DocumentFormat: 'JSON'}]});
  }, region, signal());
  assert.deepEqual(owned, [{id:name}]);
  const content = await getDocumentVersion(async (_, request) => {
    assert.equal(request.headers['X-Amz-Target'], 'AmazonSSM.GetDocument');
    assert.deepEqual(JSON.parse(request.body), {Name: name, DocumentVersion:'2', DocumentFormat:'JSON'});
    return ok({Name: name, DocumentVersion:'2', CreatedDate: 1000, Content:'{"definition":"example"}'});
  }, region, signal(), name, '2', 1000);
  assert.deepEqual(content, {id:'2', content:'{"definition":"example"}'});
  await assert.rejects(getDocumentVersion(
    async () => ok({Name:name, DocumentVersion:'1', CreatedDate: 1000, Content:'{}'}), region, signal(), name, '2', 1000),
    /selected document version/);
  await assert.rejects(getDocumentVersion(
    async () => ok({Name:name, DocumentVersion:'2', CreatedDate: 2000, Content:'{}'}), region, signal(), name, '2', 1000),
    /selected document version/);
  await assert.rejects(getDocumentVersion(
    async () => {throw Error('AccessDeniedException');}, region, signal(), name, '1', 1000),
    /AccessDeniedException/);
});

const sha = '0123456789abcdef'.repeat(4);
const saved = {
  Name: name, DocumentVersion: '1', DefaultVersion: '1', LatestVersion: '4', CreatedDate: 1000.125,
  Owner: '000000000000', DocumentType: 'Command', DocumentFormat: 'JSON', SchemaVersion: '2.2',
  Status: 'Active', HashType: 'Sha256', Hash: sha,
};
const metadata = Document => ok({Document});

test('describes only the saved default definition with the existing scoped native request', async () => {
  const calls = [], owner = signal();
  const result = await describeDefaultDocument(async (path, opts) => {
    calls.push([path, opts]);
    return metadata({...saved, Content: 'not metadata', SharedAccounts: ['not supported']});
  }, region, owner, name);
  assert.deepEqual(calls, [['/', {
    method:'POST', redirect:'error', signal:owner,
    headers:{'Content-Type':'application/x-amz-json-1.1', 'X-Amz-Target':'AmazonSSM.DescribeDocument', 'X-Simulator-Region':region},
    body:JSON.stringify({Name:name,DocumentVersion:'$DEFAULT'}),
  }]]);
  assert.deepEqual(result, {
    defaultVersion:'1', latestVersion:'4', created:1000.125, owner:'000000000000',
    type:'Command', format:'JSON', schema:'2.2', status:'Active', sha256:sha,
  });
});

test('invalid names and refused descriptions do not fall back to GetDocument or ListDocumentVersions', async () => {
  let calls = [];
  const native = async (_, request) => {
    calls.push(request.headers['X-Amz-Target']);
    return {ok:false,status:403,json:() => assert.fail('denied content must not be parsed by the client')};
  };
  for (const invalid of [undefined,'','a','AWS-Example','arn:aws:ssm:us-east-1:000000000000:document/Test','bad%2Fname']) {
    await assert.rejects(describeDefaultDocument(native,region,signal(),invalid),/Invalid local document name/);
  }
  assert.deepEqual(calls,[]);
  await assert.rejects(describeDefaultDocument(native,region,signal(),name),/HTTP 403/);
  assert.deepEqual(calls,['AmazonSSM.DescribeDocument']);
});

test('refuses description not bound to the selected local default version', async () => {
  for (const value of [null,{},[],{...saved,Name:'other-document'},{...saved,DocumentVersion:'4'},
    {...saved,LatestVersion:'0'},{...saved,LatestVersion:'001'},{...saved,LatestVersion:'101'},
    {...saved,DocumentVersion:'2',DefaultVersion:'2',LatestVersion:'1'},
    {...saved,CreatedDate:'1000.125'},{...saved,CreatedDate:Infinity},{...saved,CreatedDate:9e18},
    {...saved,Hash:'1'.repeat(63)},{...saved,HashType:'Sha1'},{...saved,Hash:sha.toUpperCase()},
    {...saved,Owner:'unrelated'},{...saved,DocumentFormat:'YAML'},{...saved,DocumentType:'Automation'},
    {...saved,Status:'Failed'},{...saved,SchemaVersion:'1.2'},
  ]) {
    await assert.rejects(describeDefaultDocument(async () => metadata(value),region,signal(),name),/Metadata does not match/);
  }
});

test('does not issue a canceled describe or publish metadata whose scope retired during body read', async () => {
  const first = new AbortController();
  first.abort();
  await assert.rejects(describeDefaultDocument(() => assert.fail('no request'),region,first.signal,name),{name:'AbortError'});
  const late = new AbortController();
  await assert.rejects(describeDefaultDocument(async () => ({ok:true,json:async () => {
    late.abort();
    return {Document:saved};
  }}),region,late.signal,name),{name:'AbortError'});
});
