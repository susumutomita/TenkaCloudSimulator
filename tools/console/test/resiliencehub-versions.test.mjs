import assert from 'node:assert/strict';
import {test} from 'node:test';
import {requestFailure} from '../src/request-failure.mjs';
import {describeTemplate, draftProblem, listAppVersions, publishVersion, putDraft, resilienceHubApp, resilienceHubTemplateBytes,
  resilienceHubVersionOperations, templateLoader, templateSummary, versionNameProblem, versionRow} from '../src/resiliencehub-versions.mjs';

const region = 'us-east-1';
const arn = 'arn:aws:resiliencehub:us-east-1:000000000000:app/0f1e2d3c-4b5a-4978-8695-a4b3c2d1e0f9';
const app = {arn, name: 'shop'};
const service = {model: 'resiliencehub', operations: ['CreateApp', ...resilienceHubVersionOperations]};
const detail = {appArn: arn, name: 'shop'};
const created = Date.UTC(2026, 10, 6, 12, 0, 0, 456) / 1000;
const item = (identifier, extra = {}) => ({appVersion: String(identifier), identifier, creationTime: created, ...extra});
const body = JSON.stringify({resources: [{logicalResourceId: {identifier: 'orders'}, type: 'AWS::DynamoDB::Table', name: 'orders'}],
  appComponents: [{name: 'data', type: 'AWS::ResilienceHub::DatabaseAppComponent', resourceNames: ['orders']}, {name: 'empty', type: 'T'}],
  excludedResources: {logicalResourceIds: [{identifier: 'old'}]}, version: 2.0});

function recorder(...answers) {
  const calls = [];
  const request = async (path, options) => {
    calls.push({path, ...options, input: JSON.parse(options.body)});
    const answer = answers.shift();
    if (!answer) throw Error('unexpected request ' + path);
    const status = answer.status || 200, text = answer.raw !== undefined ? answer.raw : JSON.stringify(answer.body ?? answer);
    // Like the console's shared request function, a refused call throws.
    if (status >= 400) throw requestFailure({status, text, errorType: answer.type});
    return {ok: true, status, text: async () => text};
  };
  return {request, calls};
}

function deferred() {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return {promise, resolve, reject};
}

test('only an application of the selected Region with all four version operations bound gets the panel', () => {
  assert.deepEqual(resilienceHubApp(service, {kind: 'app'}, detail, region), app);
  for (const missing of resilienceHubVersionOperations)
    assert.equal(resilienceHubApp({...service, operations: service.operations.filter(name => name !== missing)}, {kind: 'app'}, detail, region), null, missing);
  assert.equal(resilienceHubApp({...service, model: 'serverlessrepo'}, {kind: 'app'}, detail, region), null);
  assert.equal(resilienceHubApp(service, {kind: 'resiliencyPolicy'}, detail, region), null);
  assert.equal(resilienceHubApp(service, {kind: 'app'}, detail, 'ap-northeast-1'), null);
  assert.equal(resilienceHubApp(service, {kind: 'app'}, null, region), null);
  for (const changed of [{name: ''}, {name: 7}, {appArn: arn + 'x'}, {appArn: arn.replace('resiliencehub', 's3')}, {appArn: arn.replace(':app/', ':resiliency-policy/')}, {appArn: undefined}])
    assert.equal(resilienceHubApp(service, {kind: 'app'}, {...detail, ...changed}, region), null, JSON.stringify(changed));
});

test('version rows keep only checked members and show epoch seconds as a time', () => {
  assert.deepEqual(versionRow(item(1, {versionName: 'v1'})), {version: '1', identifier: 1, name: 'v1', created: '2026-11-06T12:00:00.456Z'});
  assert.deepEqual(versionRow({...item(2), appVersion: 'release'}), {version: 'release', identifier: 2, name: '', created: '2026-11-06T12:00:00.456Z'});
  for (const changed of [{appVersion: '2'}, {appVersion: 'draft'}, {appVersion: 1}, {identifier: 0}, {identifier: 1.5}, {identifier: '1'}, {creationTime: '2026-11-06T12:00:00Z'},
    {creationTime: -1}, {creationTime: Infinity}, {versionName: 7}, {versionName: 'two words'}, {versionName: ''}])
    assert.throws(() => versionRow({...item(1), ...changed}), /Invalid application version/, JSON.stringify(changed));
  assert.throws(() => versionRow(null), /Invalid application version/);
});

test('the list follows every page token once and sends the first page without one', async () => {
  const {request, calls} = recorder({appVersions: [item(1), item(2)], nextToken: 'a'}, {appVersions: [item(3)], nextToken: 'b'}, {appVersions: [{...item(4), appVersion: 'release'}]});
  const rows = await listAppVersions(request, region, app);
  assert.deepEqual(rows.map(row => row.version), ['1', '2', '3', 'release']);
  assert.deepEqual(calls.map(call => call.input), [{appArn: arn}, {appArn: arn, nextToken: 'a'}, {appArn: arn, nextToken: 'b'}]);
  for (const call of calls) {
    assert.equal(call.path, '/list-app-versions');
    assert.equal(call.method, 'POST');
    assert.equal(call.redirect, 'error');
    assert.deepEqual(call.headers, {'Content-Type': 'application/json', 'X-Simulator-Service': 'resiliencehub', 'X-Simulator-Region': region});
  }
  assert.deepEqual(await listAppVersions(recorder({appVersions: [], nextToken: null}).request, region, app), []);
});

test('a list that is not one, a repeated or empty token and an endless list are reported', async () => {
  await assert.rejects(listAppVersions(recorder({versions: []}).request, region, app), /Invalid application version list/);
  await assert.rejects(listAppVersions(recorder({status: 204, raw: ''}).request, region, app), /Invalid application version list/);
  await assert.rejects(listAppVersions(recorder({raw: 'not json'}).request, region, app), /Invalid application version list/);
  await assert.rejects(listAppVersions(recorder({appVersions: [item(1)], nextToken: 'a'}, {appVersions: [item(2)], nextToken: 'a'}).request, region, app), /page token/);
  await assert.rejects(listAppVersions(recorder({appVersions: [item(1)], nextToken: ''}).request, region, app), /page token/);
  await assert.rejects(listAppVersions(recorder({appVersions: [item(1)], nextToken: 7}).request, region, app), /page token/);
  await assert.rejects(listAppVersions(recorder({appVersions: [], nextToken: 'a'}).request, region, app), /page token/);
  const endless = recorder(...[1, 2, 3, 4, 5, 6].map(n => ({appVersions: [item(n)], nextToken: 't' + n})));
  await assert.rejects(listAppVersions(endless.request, region, app), /more pages/);
  assert.equal(endless.calls.length, 5);
  await assert.rejects(listAppVersions(recorder({status: 403, body: {message: 'denied by policy'}}).request, region, app), /^Error: 403: denied by policy$/);
  await assert.rejects(listAppVersions(recorder({status: 500, raw: ''}).request, region, app), /^Error: 500: $/);
});

test('a template is read for the requested version only; a missing one is not an error', async () => {
  const {request, calls} = recorder({appArn: arn, appVersion: 'release', appTemplateBody: body});
  const template = await describeTemplate(request, region, app, 'release');
  assert.equal(template.body, body);
  assert.deepEqual(template.summary, {resources: [{name: 'orders', type: 'AWS::DynamoDB::Table'}],
    components: [{name: 'data', type: 'AWS::ResilienceHub::DatabaseAppComponent', resources: 1}, {name: 'empty', type: 'T', resources: 0}], excluded: 1});
  assert.deepEqual(calls[0].input, {appArn: arn, appVersion: 'release'});
  assert.equal(calls[0].path, '/describe-app-version-template');
  assert.deepEqual(await describeTemplate(recorder({status: 404, type: 'ResourceNotFoundException', body: {message: 'The app has no draft version template.'}}).request, region, app, 'draft'),
    {version: 'draft', missing: 'The app has no draft version template.'});
  // Only the not-found answer is a result; any other 404 or refusal is an error.
  await assert.rejects(describeTemplate(recorder({status: 404, body: {message: 'no route'}}).request, region, app, 'draft'), /404: no route/);
  await assert.rejects(describeTemplate(recorder({status: 403, body: {message: 'denied'}}).request, region, app, 'draft'), /denied/);
  for (const answer of [{appArn: arn + 'x', appVersion: 'draft', appTemplateBody: body}, {appArn: arn, appVersion: 'release', appTemplateBody: body},
    {appArn: arn, appVersion: 'draft'}, {status: 204, raw: ''}])
    await assert.rejects(describeTemplate(recorder(answer).request, region, app, 'draft'), /Invalid application version template/, JSON.stringify(answer));
  await assert.rejects(describeTemplate(recorder({appArn: arn, appVersion: 'draft', appTemplateBody: '[]'}).request, region, app, 'draft'), /not a JSON object/);
});

test('a template summary reports what it cannot read instead of guessing', () => {
  assert.deepEqual(templateSummary('{}'), {resources: [], components: [], excluded: 0});
  assert.throws(() => templateSummary('{'), /not JSON/);
  assert.throws(() => templateSummary('null'), /not a JSON object/);
  assert.throws(() => templateSummary('{"resources":{}}'), /unexpected structure/);
  assert.throws(() => templateSummary('{"appComponents":"x"}'), /unexpected structure/);
});

test('a draft is checked before it is sent and stored for this application', async () => {
  assert.equal(draftProblem(''), 'empty');
  assert.equal(draftProblem('  \n'), 'empty');
  assert.equal(draftProblem('{'), 'json');
  assert.equal(draftProblem('[]'), 'object');
  assert.equal(draftProblem('null'), 'object');
  assert.equal(draftProblem('{"additionalInfo":{"k":"' + 'x'.repeat(resilienceHubTemplateBytes) + '"}}'), 'size');
  // The quota counts bytes: 17,067 three-byte characters are 51,201 bytes.
  assert.equal(draftProblem('あ'.repeat(17067)), 'size');
  assert.equal(draftProblem(body), '');
  const {request, calls} = recorder({appArn: arn, appVersion: 'draft'});
  await putDraft(request, region, app, body);
  assert.deepEqual(calls[0].input, {appArn: arn, appTemplateBody: body});
  assert.equal(calls[0].path, '/put-draft-app-version-template');
  const refused = recorder();
  await assert.rejects(putDraft(refused.request, region, app, '['), /cannot be sent/);
  assert.equal(refused.calls.length, 0);
  await assert.rejects(putDraft(recorder({status: 400, body: {message: 'resources of appTemplateBody must be an array.'}}).request, region, app, body), /must be an array/);
  await assert.rejects(putDraft(recorder({status: 204, raw: ''}).request, region, app, body), /Invalid draft template result/);
  await assert.rejects(putDraft(recorder({appArn: arn, appVersion: 'release'}).request, region, app, body), /Invalid draft template result/);
});

test('a publish sends the version name only when one was given and checks the answer', async () => {
  assert.equal(versionNameProblem(''), '');
  assert.equal(versionNameProblem('v1'), '');
  assert.equal(versionNameProblem('x'.repeat(50)), '');
  assert.equal(versionNameProblem('x'.repeat(51)), 'name');
  assert.equal(versionNameProblem('two words'), 'name');
  const named = recorder({appArn: arn, appVersion: 'release', identifier: 3, versionName: 'v3'});
  assert.equal(await publishVersion(named.request, region, app, 'v3'), 3);
  assert.deepEqual(named.calls[0].input, {appArn: arn, versionName: 'v3'});
  assert.equal(named.calls[0].path, '/publish-app-version');
  const unnamed = recorder({appArn: arn, appVersion: 'release', identifier: 4});
  assert.equal(await publishVersion(unnamed.request, region, app, ''), 4);
  assert.deepEqual(unnamed.calls[0].input, {appArn: arn});
  const refused = recorder();
  await assert.rejects(publishVersion(refused.request, region, app, 'two words'), /cannot be sent/);
  assert.equal(refused.calls.length, 0);
  for (const answer of [{appArn: arn, appVersion: 'draft', identifier: 1}, {appArn: arn + 'x', appVersion: 'release', identifier: 1}, {appArn: arn, appVersion: 'release', identifier: 0},
    {appArn: arn, appVersion: 'release', identifier: 1, versionName: 'other'}, {status: 204, raw: ''}])
    await assert.rejects(publishVersion(recorder(answer).request, region, app, ''), /Invalid publish result/, JSON.stringify(answer));
  await assert.rejects(publishVersion(recorder({appArn: arn, appVersion: 'release', identifier: 1}).request, region, app, 'v1'), /Invalid publish result/);
  await assert.rejects(publishVersion(recorder({status: 400, body: {message: 'The app has no draft template to publish'}}).request, region, app, ''), /no draft template/);
});

test('selecting another version aborts the earlier load, clears its template and drops its late answer', async () => {
  const loads = {}, states = [];
  const loader = templateLoader((version, signal) => { loads[version] = {...deferred(), signal}; return loads[version].promise; }, state => states.push(state));
  const first = loader.select('1');
  assert.deepEqual(states.at(-1), {version: '1', loading: true, template: null, missing: '', error: ''});
  const second = loader.select('draft');
  assert.equal(loads['1'].signal.aborted, true);
  assert.equal(loads.draft.signal.aborted, false);
  // The new selection shows nothing of the old one while it loads.
  assert.deepEqual(states.at(-1), {version: 'draft', loading: true, template: null, missing: '', error: ''});
  loads.draft.resolve({version: 'draft', body: '{}'});
  await second;
  assert.deepEqual(states.at(-1), {version: 'draft', loading: false, template: {version: 'draft', body: '{}'}, missing: '', error: ''});
  // The answer for the earlier selection arrives last and changes nothing.
  const settled = states.length;
  loads['1'].resolve({version: '1', body: '{"version":1}'});
  await first;
  assert.equal(states.length, settled);
  assert.equal(states.at(-1).version, 'draft');
});

test('a late failure of an earlier selection does not replace the current template, and each outcome has its own state', async () => {
  const loads = {}, states = [];
  const loader = templateLoader(version => { loads[version] = deferred(); return loads[version].promise; }, state => states.push(state));
  const first = loader.select('1'), second = loader.select('release');
  loads.release.resolve({version: 'release', body: '{}'});
  await second;
  loads['1'].reject(Error('denied'));
  await first;
  assert.deepEqual(states.at(-1), {version: 'release', loading: false, template: {version: 'release', body: '{}'}, missing: '', error: ''});
  const missing = loader.select('draft');
  loads.draft.resolve({version: 'draft', missing: 'The app has no draft version template.'});
  await missing;
  assert.deepEqual(states.at(-1), {version: 'draft', loading: false, template: null, missing: 'The app has no draft version template.', error: ''});
  const failing = loader.select('2');
  loads['2'].reject(Error('denied by policy'));
  await failing;
  assert.deepEqual(states.at(-1), {version: '2', loading: false, template: null, missing: '', error: 'denied by policy'});
  // After the panel stops, an answer still in flight is dropped.
  const stopped = loader.select('release'), before = states.length;
  loader.stop();
  loads.release.resolve({version: 'release', body: '{}'});
  await stopped;
  assert.equal(states.length, before);
});
