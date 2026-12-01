import assert from 'node:assert/strict';
import test from 'node:test';
import {readDNSHistory} from '../src/gcp-dns-history.mjs';

const project = 'test-project', zone = {id: '73', dnsName: 'example.test.'};
const path = '/_simulator/providers/gcp/dns/v1/projects/test-project/managedZones/73/changes';
const record = {kind: 'dns#resourceRecordSet', name: 'www.example.test.', type: 'A', ttl: 300, rrdatas: ['192.0.2.3']};
const change = (id, values = {}) => ({
  kind: 'dns#change', id, startTime: '2026-11-29T02:14:40.123456789Z', status: 'done',
  isServing: false, additions: [record], deletions: [], ...values,
});
const reply = page => async () => ({ok: true, json: async () => page});

test('native local change list uses the configured project and numeric zone; marker is opaque', async () => {
  const marker = 'a+?&b=日本', signal = new AbortController().signal, calls = [];
  const request = async (...args) => {
    calls.push(args);
    return reply(calls.length === 1
      ? {changes: [change('11'), change('10')], nextPageToken: marker} : {changes: [change('9')]})();
  };
  assert.deepEqual(await readDNSHistory(request, project, zone, '', signal), {changes: [change('11'), change('10')], next: marker});
  assert.deepEqual(await readDNSHistory(request, project, zone, marker, signal), {changes: [change('9')], next: ''});
  assert.deepEqual(calls.map(([url, opts]) => [new URL(url, 'http://127.0.0.1').pathname, opts]), [
    [path, {method: 'GET', redirect: 'error', signal}], [path, {method: 'GET', redirect: 'error', signal}],
  ]);
  assert.equal(new URL(calls[0][0], 'http://127.0.0.1').searchParams.has('pageToken'), false);
  assert.deepEqual(Object.fromEntries(new URL(calls[1][0], 'http://127.0.0.1').searchParams),
    {maxResults: '10', sortBy: 'changeSequence', sortOrder: 'descending', pageToken: marker});
});

test('reject invalid scopes or oversized tokens without a request; empty history is valid', async () => {
  const forbidden = () => assert.fail('No request for invalid selection or prior abort');
  for (const invalid of ['https://localhost', '../other', 'other/', 2, ' bad']) {
    await assert.rejects(readDNSHistory(forbidden, invalid, zone), {code: 'scope'});
  }
  for (const invalid of [{...zone,id:'my-zone'}, {...zone,id:'73/changes'}, {...zone,id:'073'}, {...zone,dnsName:'child.com'}]) {
    await assert.rejects(readDNSHistory(forbidden, project, invalid), {code: 'scope'});
  }
  await assert.rejects(readDNSHistory(forbidden, project, zone, 'a'.repeat(4097)), {code:'page'});
  const aborted = new AbortController();
  aborted.abort();
  await assert.rejects(readDNSHistory(forbidden, project, zone, '', aborted.signal), {name: 'AbortError'});
  assert.deepEqual(await readDNSHistory(reply({changes:[]}), project, zone), {changes:[], next:''});
});

test('malformed or out-of-zone change receipts, misleading serving state and invalid cursors never display', async () => {
  for (const malformed of [null, {changes:null}, {changes:[], nextPageToken:'nonempty'}, {changes:[change('9')], nextPageToken:'same'},
    {changes:[change('9')], nextPageToken:42}, {changes:[change('9'), change('9')]}, {changes:[change('9'),change('10')]},
    {changes:Array.from({length:11}, (_, i) => change(String(11-i)))},
    {changes:[change('1', {isServing:true})]}, {changes:[change('3', {status:'pending'})]},
    {changes:[change('2', {startTime:'unknown'})]}, {changes:[change('2', {additions:[]})]},
    {changes:[change('2', {additions:[{...record,name:'www.other.test.'}]})]},
    {changes:[change('2', {additions:[{...record,name:'notexample.test.'}]})]},
    {changes:[change('2', {additions:[{...record,rrdatas:[]}]})]}]) {
    await assert.rejects(readDNSHistory(reply(malformed), project, zone, 'same'), {code:'page'});
  }
});

test('denied bodies are never parsed and cancellation blocks a late header or JSON result', async () => {
  await assert.rejects(readDNSHistory(async () => { throw Error('403: intended refusal'); }, project, zone), {code:'denied'});
  await assert.rejects(readDNSHistory(async () => ({status:403, json() { assert.fail('denied body'); }}), project, zone), {code:'denied'});
  await assert.rejects(readDNSHistory(async () => ({status:500, json() { assert.fail('failed request body'); }}), project, zone), {code:'read'});
  const duringHeaders = new AbortController(), duringBody = new AbortController();
  await assert.rejects(readDNSHistory(async () => {
    duringHeaders.abort();
    return {ok:true, json() { assert.fail('aborted body read'); }};
  }, project, zone, '', duringHeaders.signal), {name:'AbortError'});
  await assert.rejects(readDNSHistory(async () => ({ok:true, json() {
    duringBody.abort(); return {changes:[change('9')], nextPageToken:'late'};
  }}), project, zone, '', duringBody.signal), {name:'AbortError'});
});
