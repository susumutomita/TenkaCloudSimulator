import assert from 'node:assert/strict';
import {test} from 'node:test';
import {fraudCall, fraudDetector, fraudDetectorOperations, fraudEventType, fraudModelOperations, fraudPages, latestOnly, listModels, listRules, listVersions,
  predictionInput, predictionRows} from '../src/fraud-detector.mjs';

const region = 'us-east-1';
const service = {model: 'frauddetector', operations: ['PutDetector', ...fraudDetectorOperations, ...fraudModelOperations]};
const arn = path => 'arn:aws:frauddetector:us-east-1:000000000000:' + path;
const row = {detectorId: 'payments', eventTypeName: 'purchase', arn: arn('detector/payments')};
const detector = {id: 'payments', eventType: 'purchase'};

// Answers are JSON bodies, {status, body} errors or {text} raw bodies, in call order.
function recorder(...answers) {
  const calls = [];
  const request = async (path, options) => {
    calls.push({path, ...options, input: JSON.parse(options.body)});
    const answer = answers.shift();
    if (!answer) throw Error('unexpected request');
    if (answer.status) return {ok: false, status: answer.status, text: async () => answer.text ?? JSON.stringify(answer.body)};
    return {ok: true, status: 200, text: async () => answer.text ?? JSON.stringify(answer)};
  };
  return {request, calls};
}

test('only a detector or event type of the selected Region with the read operations bound gets a panel', () => {
  assert.deepEqual(fraudDetector(service, {kind: 'detector'}, row, region), detector);
  assert.equal(fraudDetector({...service, operations: ['DescribeDetector', 'GetRules']}, {kind: 'detector'}, row, region), null);
  assert.equal(fraudDetector({...service, model: 'forecast'}, {kind: 'detector'}, row, region), null);
  assert.equal(fraudDetector(service, {kind: 'eventType'}, row, region), null);
  assert.equal(fraudDetector(service, {kind: 'detector'}, row, 'eu-west-1'), null);
  assert.equal(fraudDetector(service, {kind: 'detector'}, null, region), null);
  for (const bad of [{...row, detectorId: 'Has Space'}, {...row, detectorId: 7}, {...row, arn: undefined}, {...row, arn: arn('detector/other')}, {...row, arn: arn('rule/payments')},
    {...row, arn: row.arn.replace('frauddetector', 'forecast')}, {...row, arn: row.arn + ':x'}, {...row, eventTypeName: undefined}, {...row, eventTypeName: 'Not Valid'}])
    assert.equal(fraudDetector(service, {kind: 'detector'}, bad, region), null, JSON.stringify(bad));
  const type = {name: 'purchase', arn: arn('event-type/purchase')};
  assert.equal(fraudEventType(service, {kind: 'eventType'}, type, region), 'purchase');
  assert.equal(fraudEventType({...service, operations: fraudDetectorOperations}, {kind: 'eventType'}, type, region), null);
  assert.equal(fraudEventType(service, {kind: 'detector'}, type, region), null);
  assert.equal(fraudEventType(service, {kind: 'eventType'}, {...type, arn: arn('detector/purchase')}, region), null);
});

test('a call signs the JSON 1.1 target, accepts an empty body and shows the reported error', async () => {
  const {request, calls} = recorder({detectors: []}, {text: ''}, {text: ' \n'}, {status: 400, body: {__type: 'ValidationException', message: 'not valid'}},
    {status: 500, text: 'oops'}, {status: 400, body: {}}, {text: '['}, {text: '[1]'}, {text: 'null'});
  const signal = new AbortController().signal;
  assert.deepEqual(await fraudCall(request, region, 'GetDetectors', {maxResults: 5}, signal), {detectors: []});
  assert.deepEqual([calls[0].path, calls[0].method, calls[0].redirect, calls[0].signal, calls[0].input], ['/', 'POST', 'error', signal, {maxResults: 5}]);
  assert.deepEqual(calls[0].headers, {'Content-Type': 'application/x-amz-json-1.1', 'X-Simulator-Service': 'frauddetector', 'X-Simulator-Region': region,
    'X-Amz-Target': 'AWSHawksNestServiceFacade.GetDetectors'});
  assert.deepEqual(await fraudCall(request, region, 'PutDetector', {}), {});
  assert.deepEqual(await fraudCall(request, region, 'PutDetector', {}), {});
  await assert.rejects(fraudCall(request, region, 'PutDetector', {}), /^Error: not valid$/);
  await assert.rejects(fraudCall(request, region, 'PutDetector', {}), /returned HTTP 500/);
  await assert.rejects(fraudCall(request, region, 'PutDetector', {}), /returned HTTP 400/);
  for (let i = 0; i < 3; i++) await assert.rejects(fraudCall(request, region, 'GetDetectors', {}), /Invalid Amazon Fraud Detector response/);
});

test('paging keeps the first request tokenless and sends each returned token to the next page, twice', async () => {
  const seen = [];
  const pages = {undefined: {items: [1, 2], nextToken: 'a'}, a: {items: [3], nextToken: 'b'}, b: {items: [4], nextToken: null}};
  assert.deepEqual(await fraudPages(async token => {seen.push(token); return pages[token];}, 'items'), [1, 2, 3, 4]);
  assert.deepEqual(seen, [undefined, 'a', 'b']);
  await assert.rejects(fraudPages(async () => ({items: [1], nextToken: 'same'}), 'items'), /Invalid Amazon Fraud Detector page token/);
  await assert.rejects(fraudPages(async () => ({items: [], nextToken: 'next'}), 'items'), /page token/);
  await assert.rejects(fraudPages(async () => ({items: [1], nextToken: 7}), 'items'), /page token/);
  await assert.rejects(fraudPages(async () => ({items: [1], nextToken: ''}), 'items'), /page token/);
  await assert.rejects(fraudPages(async () => ({other: []}), 'items'), /Invalid Amazon Fraud Detector list/);
  let calls = 0;
  await assert.rejects(fraudPages(async () => ({items: [1], nextToken: 't' + calls++}), 'items'), /more pages than it can hold/);
  assert.equal(calls, 200);
});

test('detector versions come from every DescribeDetector page of the detector', async () => {
  const {request, calls} = recorder({detectorId: 'payments', detectorVersionSummaries: [{detectorVersionId: '1', status: 'INACTIVE', description: 'first', lastUpdatedTime: '2026-11-06T12:00:00Z'}], nextToken: 'p2'},
    {detectorVersionSummaries: [{detectorVersionId: '2', status: 'ACTIVE'}]});
  assert.deepEqual(await listVersions(request, region, detector), [{id: '1', status: 'INACTIVE', description: 'first', updated: '2026-11-06T12:00:00Z'}, {id: '2', status: 'ACTIVE', description: '', updated: ''}]);
  assert.deepEqual(calls.map(call => [call.headers['X-Amz-Target'].split('.')[1], call.input]), [['DescribeDetector', {detectorId: 'payments'}], ['DescribeDetector', {detectorId: 'payments', nextToken: 'p2'}]]);
  for (const bad of [{detectorVersionId: '0', status: 'DRAFT'}, {detectorVersionId: 1, status: 'DRAFT'}, {detectorVersionId: '1', status: 'DELETED'}, null])
    await assert.rejects(listVersions(recorder({detectorVersionSummaries: [bad]}).request, region, detector), /Invalid detector version/);
  await assert.rejects(listVersions(recorder({status: 400, body: {message: 'The detector payments does not exist.'}}).request, region, detector), /does not exist/);
});

test('rule versions come from every GetRules page and must belong to the detector', async () => {
  const rule = {detectorId: 'payments', ruleId: 'high', ruleVersion: '1', expression: '$amount > 1000', outcomes: ['block', 'review'], description: 'large'};
  const {request, calls} = recorder({ruleDetails: [rule], nextToken: 'p2'}, {ruleDetails: [{...rule, ruleVersion: '2', description: undefined}]});
  assert.deepEqual(await listRules(request, region, detector), [
    {key: 'high/1', id: 'high', version: '1', expression: '$amount > 1000', outcomes: 'block, review', description: 'large'},
    {key: 'high/2', id: 'high', version: '2', expression: '$amount > 1000', outcomes: 'block, review', description: ''}]);
  assert.deepEqual(calls.map(call => call.input), [{detectorId: 'payments'}, {detectorId: 'payments', nextToken: 'p2'}]);
  for (const bad of [{...rule, detectorId: 'other'}, {...rule, ruleId: 'Has Space'}, {...rule, ruleVersion: 'x'}, {...rule, expression: 5}, {...rule, outcomes: 'block'}, {...rule, outcomes: [1]}, null])
    await assert.rejects(listRules(recorder({ruleDetails: [bad]}).request, region, detector), /Invalid rule version/);
});

test('models are read from every GetModels page and only those of the event type are kept', async () => {
  const model = {modelId: 'scores', modelType: 'ONLINE_FRAUD_INSIGHTS', eventTypeName: 'purchase', description: 'd', lastUpdatedTime: '2026-11-06T12:00:00Z'};
  const {request, calls} = recorder({models: [model, {...model, modelId: 'other', eventTypeName: 'signup'}], nextToken: 'p2'}, {models: [{...model, modelType: 'TRANSACTION_FRAUD_INSIGHTS', description: undefined}]});
  assert.deepEqual(await listModels(request, region, 'purchase'), [
    {key: 'ONLINE_FRAUD_INSIGHTS/scores', id: 'scores', type: 'ONLINE_FRAUD_INSIGHTS', eventType: 'purchase', description: 'd', updated: '2026-11-06T12:00:00Z'},
    {key: 'TRANSACTION_FRAUD_INSIGHTS/scores', id: 'scores', type: 'TRANSACTION_FRAUD_INSIGHTS', eventType: 'purchase', description: '', updated: '2026-11-06T12:00:00Z'}]);
  assert.deepEqual(calls.map(call => call.input), [{}, {nextToken: 'p2'}]);
  for (const bad of [{...model, modelId: 1}, {...model, modelType: undefined}, {...model, eventTypeName: null}, null])
    await assert.rejects(listModels(recorder({models: [bad]}).request, region, 'purchase'), /Invalid model/);
});

test('a prediction request names the first field that cannot be sent', () => {
  const now = new Date(Date.UTC(2026, 10, 6, 12, 0, 0, 123));
  const form = {version: '', entityType: ' customer ', entityId: ' c-1 ', variables: '{"amount": "150.5"}'};
  assert.deepEqual(predictionInput(detector, form, now), {input: {detectorId: 'payments', eventTypeName: 'purchase', eventId: 'console-' + now.getTime(),
    eventTimestamp: '2026-11-06T12:00:00.123Z', entities: [{entityType: 'customer', entityId: 'c-1'}], eventVariables: {amount: '150.5'}}});
  assert.equal(predictionInput(detector, {...form, version: '12'}, now).input.detectorVersionId, '12');
  for (const [patch, problem] of [[{version: '0'}, 'version'], [{version: 'x'}, 'version'], [{version: '123456'}, 'version'], [{entityType: ''}, 'entityType'], [{entityType: 'Has Space'}, 'entityType'],
    [{entityId: ''}, 'entityId'], [{entityId: 'has space'}, 'entityId'], [{entityId: 'x'.repeat(257)}, 'entityId'], [{variables: '{'}, 'variables'], [{variables: '{}'}, 'variables'],
    [{variables: '[]'}, 'variables'], [{variables: 'null'}, 'variables'], [{variables: '{"amount": 5}'}, 'variables'], [{variables: '{"amount": ""}'}, 'variables'],
    [{variables: '{"": "1"}'}, 'variables'], [{variables: JSON.stringify({['n'.repeat(65)]: '1'})}, 'variables'], [{variables: JSON.stringify({amount: 'x'.repeat(8193)})}, 'variables']])
    assert.deepEqual(predictionInput(detector, {...form, ...patch}, now), {problem}, JSON.stringify(patch));
});

test('matched rules are shown as the prediction returned them', () => {
  assert.deepEqual(predictionRows({ruleResults: [{ruleId: 'high', outcomes: ['block', 'review']}, {ruleId: 'low', outcomes: []}], modelScores: []}),
    [{id: 'high', outcomes: 'block, review'}, {id: 'low', outcomes: ''}]);
  assert.deepEqual(predictionRows({ruleResults: []}), []);
  for (const bad of [{}, null, {ruleResults: [null]}, {ruleResults: [{ruleId: 1, outcomes: []}]}, {ruleResults: [{ruleId: 'a', outcomes: 'block'}]}, {ruleResults: [{ruleId: 'a', outcomes: [1]}]}])
    assert.throws(() => predictionRows(bad), /Invalid prediction/, JSON.stringify(bad));
});

test('the answer of an earlier request that resolves last, or of a changed form, is dropped', async () => {
  const guard = latestOnly();
  const shown = [];
  let finishFirst, finishSecond;
  const run = async (promise) => {const current = guard.begin(); const value = await promise; if (current()) shown.push(value);};
  const first = run(new Promise(resolve => {finishFirst = resolve;}));
  const second = run(new Promise(resolve => {finishSecond = resolve;}));
  finishSecond('second'); await second;
  finishFirst('first'); await first;
  assert.deepEqual(shown, ['second']);
  let finishThird;
  const third = run(new Promise(resolve => {finishThird = resolve;}));
  guard.cancel();
  finishThird('third'); await third;
  assert.deepEqual(shown, ['second']);
  const fourth = guard.begin();
  assert.equal(fourth(), true);
});
