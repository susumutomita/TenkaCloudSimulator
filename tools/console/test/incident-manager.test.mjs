import test from 'node:test';
import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import {callApi, describe, detailRows, epochText, eventRows, followPages, impactLabel, incidentRows, noteRequest, relatedRows, replicationRow, resolveRequest} from '../src/incident-manager.mjs';

const arn = 'arn:aws:ssm-incidents::000000000000:incident-record/p/1';

test('label impact codes and format epoch seconds exactly', () => {
  assert.equal(impactLabel(1), '1 Critical');
  assert.equal(impactLabel(5), '5 No impact');
  assert.equal(impactLabel(9), '-');
  assert.equal(epochText(Date.UTC(2026, 10, 6, 12, 0, 0) / 1000), '2026-11-06T12:00:00.000Z');
  assert.equal(epochText(undefined), '-');
  assert.equal(epochText(-1), '-');
});

test('send reads as GET with a query and writes as POST with a JSON body', () => {
  assert.deepEqual(describe('GetIncidentRecord', {arn}), {path: '/getIncidentRecord?arn=' + encodeURIComponent(arn), method: 'GET'});
  assert.deepEqual(describe('ListIncidentRecords', {nextToken: 'x'}), {path: '/listIncidentRecords', method: 'POST', body: '{"nextToken":"x"}'});
  assert.deepEqual(resolveRequest(arn), {path: '/updateIncidentRecord', method: 'POST', body: JSON.stringify({arn, status: 'RESOLVED'})});
  const note = noteRequest(arn, 'paged nobody', Date.UTC(2026, 10, 6, 12, 0, 0, 250));
  assert.deepEqual(JSON.parse(note.body), {incidentRecordArn: arn, eventType: 'Note', eventData: 'paged nobody', eventTime: '2026-11-06T12:00:00.250Z'});
});

test('follow tokens until they end and flag a list cut at the page cap', async () => {
  const calls = [];
  const source = tokens => async token => { calls.push(token); const n = tokens.indexOf(token); return {items: [n], next: tokens[n + 1] || ''}; };
  assert.deepEqual(await followPages(source(['', 'a', 'b'])), {items: [0, 1, 2], truncated: false});
  assert.deepEqual(calls, ['', 'a', 'b']);
  assert.deepEqual(await followPages(source(['', 'a', 'b', 'c']), 2), {items: [0, 1], truncated: true});
});

test('show incident summaries and refuse a response that is not the official shape', () => {
  const valid = {arn, title: 'Outage', status: 'RESOLVED', impact: 2, creationTime: 1793966400, resolvedTime: 1793970000};
  assert.deepEqual(incidentRows({incidentRecordSummaries: [valid], nextToken: 'n'}), {items: [{arn, title: 'Outage', status: 'RESOLVED', impact: 2,
    created: '2026-11-06T12:00:00.000Z', resolved: '2026-11-06T13:00:00.000Z'}], next: 'n'});
  assert.equal(incidentRows({incidentRecordSummaries: [{...valid, status: 'OPEN', resolvedTime: undefined}]}).items[0].resolved, '-');
  for (const data of [null, {}, {incidentRecordSummaries: [], nextToken: 5}, {incidentRecordSummaries: [null]},
    {incidentRecordSummaries: [{...valid, status: 'CLOSED'}]}, {incidentRecordSummaries: [{...valid, impact: '2'}]}, {incidentRecordSummaries: [{...valid, creationTime: 'x'}]}]) {
    assert.throws(() => incidentRows(data), /Invalid/, JSON.stringify(data));
  }
});

test('show timeline events and related items from the official shapes only', () => {
  assert.deepEqual(eventRows({eventSummaries: [{eventId: 'e', eventType: 'Note', eventTime: 0, eventUpdatedTime: 60}]}),
    {items: [{id: 'e', type: 'Note', time: '1970-01-01T00:00:00.000Z', updated: '1970-01-01T00:01:00.000Z'}], next: ''});
  assert.throws(() => eventRows({eventSummaries: [{eventId: 'e', eventType: 'Note'}]}), /Invalid/);
  assert.throws(() => eventRows({}), /Invalid/);
  assert.deepEqual(relatedRows({relatedItems: [{generatedId: 'related-item/OTHER/A', title: 't', identifier: {type: 'OTHER', value: {url: 'https://x.test'}}}], nextToken: 'm'}),
    {items: [{id: 'related-item/OTHER/A', type: 'OTHER', title: 't', kind: 'url', target: 'https://x.test'}], next: 'm'});
  assert.throws(() => relatedRows({relatedItems: [{generatedId: 'x', identifier: {type: 'OTHER'}}]}), /Invalid/);
});

test('show the replication set and an incident record', () => {
  assert.deepEqual(replicationRow({replicationSet: {status: 'ACTIVE', deletionProtected: true, regionMap: {'us-east-1': {status: 'ACTIVE', sseKmsKeyId: 'k'}}}}),
    {status: 'ACTIVE', protected: true, regions: [{name: 'us-east-1', status: 'ACTIVE', key: 'k'}]});
  assert.throws(() => replicationRow({replicationSet: {status: 'ACTIVE', regionMap: {}}}), /Invalid/);
  const record = {arn, title: 'T', status: 'OPEN', impact: 3, creationTime: 0, dedupeString: 'd', incidentRecordSource: {source: 'aws.ssm-incidents.custom'}};
  assert.deepEqual(detailRows({incidentRecord: record}), {arn, title: 'T', summary: '', status: 'OPEN', impact: 3, created: '1970-01-01T00:00:00.000Z',
    resolved: '-', modifiedBy: '-', dedupe: 'd', source: 'aws.ssm-incidents.custom'});
  assert.throws(() => detailRows({incidentRecord: {...record, status: 'x'}}), /Invalid/);
});

test('resolve succeeds when the server answers 204 with no body', async () => {
  const sent = [];
  const request = async (path, options) => { sent.push({path, options}); return new Response(null, {status: 204}); };
  const data = await callApi(request, resolveRequest(arn), {region: 'us-east-1', signal: undefined});
  assert.deepEqual(data, {});
  assert.equal(sent[0].path, '/updateIncidentRecord');
  assert.equal(sent[0].options.method, 'POST');
  assert.equal(sent[0].options.headers['X-Simulator-Region'], 'us-east-1');
  assert.equal(sent[0].options.headers['X-Simulator-Service'], 'ssm-incidents');
});

test('read a JSON reply body and report a failed reply with its message', async () => {
  const ok = async () => new Response(JSON.stringify({replicationSetArns: ['a']}), {status: 200});
  assert.deepEqual(await callApi(ok, describe('ListReplicationSets'), {region: 'us-east-1'}), {replicationSetArns: ['a']});
  const failed = async () => ({ok: false, text: async () => '{"message":"denied"}'});
  await assert.rejects(callApi(failed, describe('ListReplicationSets'), {region: 'us-east-1'}), /denied/);
});

// Run the panel's own request closures (call, load, open, change) from its
// source with injected state setters: not a React mount, DOM or browser test.
// Resolve answers 204 with no body, so a panel that parses replies itself with
// response.json() instead of callApi fails here.
const panelSource = readFileSync(new URL('../src/incident-manager.jsx', import.meta.url), 'utf8');
const panelStart = panelSource.indexOf('  const pending = useRef(null);');
const panelEnd = panelSource.indexOf('  useEffect(() =>', panelStart);
assert.ok(panelStart >= 0 && panelEnd > panelStart, 'panel action anchors');
const panelInjected = ['useRef', 'request', 'region', 'setLoading', 'setError', 'setSet', 'setIncidents', 'setChosen', 'setNote',
  'callApi', 'describe', 'detailRows', 'eventRows', 'followPages', 'incidentRows', 'relatedRows', 'replicationRow'];
const panelActions = new Function(...panelInjected, panelSource.slice(panelStart, panelEnd) + ';return {load, open, change};');

function panel(replies) {
  const sent = [], errors = [], chosen = [], notes = [];
  const request = async (path, options) => {
    sent.push({path, method: options.method, body: options.body});
    const reply = replies[path.split('?')[0]];
    assert.ok(reply, 'unexpected request ' + path);
    return reply();
  };
  const set = () => {};
  const actions = panelActions(initial => ({current: initial}), request, 'us-east-1', set, message => errors.push(message), set, set,
    value => chosen.push(value), value => notes.push(value), callApi, describe, detailRows, eventRows, followPages, incidentRows, relatedRows, replicationRow);
  return {actions, sent, errors: () => errors.filter(Boolean), chosen, notes};
}

const json = body => () => new Response(JSON.stringify(body), {status: 200, headers: {'Content-Type': 'application/json'}});
const resolvedRecord = {arn, title: 'Outage', status: 'RESOLVED', impact: 2, creationTime: 1793966400, resolvedTime: 1793970000};
const reload = {
  '/listReplicationSets': json({replicationSetArns: ['arn:aws:ssm-incidents::000000000000:replication-set/s']}),
  '/getReplicationSet': json({replicationSet: {status: 'ACTIVE', deletionProtected: false, regionMap: {'us-east-1': {status: 'ACTIVE'}}}}),
  '/listIncidentRecords': json({incidentRecordSummaries: [resolvedRecord]}),
  '/getIncidentRecord': json({incidentRecord: resolvedRecord}),
  '/listTimelineEvents': json({eventSummaries: []}),
  '/listRelatedItems': json({relatedItems: []}),
};

test('the panel resolves an incident on a 204 reply with no body and reloads it', async () => {
  const p = panel({...reload, '/updateIncidentRecord': () => new Response(null, {status: 204})});
  await p.actions.change(resolveRequest(arn), arn);
  assert.deepEqual(p.errors(), []);
  assert.deepEqual(p.sent[0], {path: '/updateIncidentRecord', method: 'POST', body: JSON.stringify({arn, status: 'RESOLVED'})});
  assert.deepEqual(p.sent.map(s => s.path.split('?')[0]).slice(1), Object.keys(reload));
  assert.deepEqual(p.notes, ['']);
  assert.equal(p.chosen.at(-1).detail.status, 'RESOLVED');
});

test('the panel reports a refused resolve with its message and reloads nothing', async () => {
  const p = panel({'/updateIncidentRecord': () => new Response('{"message":"denied"}', {status: 403})});
  // A request function that returns a non-2xx reply instead of throwing is refused by callApi too.
  await p.actions.change(resolveRequest(arn), arn);
  assert.deepEqual(p.errors(), ['denied']);
  assert.equal(p.sent.length, 1);
  assert.deepEqual(p.chosen, []);
});
