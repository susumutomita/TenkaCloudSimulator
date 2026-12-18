import test from 'node:test';
import assert from 'node:assert/strict';
import {alertRows, alertsResult, canDelete, canSave, collectPages, decodeDefinition, describeResult, failureAnswer, listWorkspaces, regionSession, encodeDefinition, errorText, parseBody, queryPath, queryResult, queryRows, selectWorkspace, workspacesPath} from '../src/amp-workspace.mjs';

test('an empty 202 body is an empty object and a JSON body is parsed', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody('{"status":{"statusCode":"ACTIVE"}}'), {status: {statusCode: 'ACTIVE'}});
});

test('definitions round-trip through base64 as UTF-8, and invalid UTF-8 is refused', () => {
  const text = 'alertmanager_config: |\n  route:\n    receiver: 既定\n';
  assert.equal(decodeDefinition(encodeDefinition(text)), text);
  assert.equal(encodeDefinition('a'), 'YQ==');
  assert.throws(() => decodeDefinition('/w=='));
});

test('ListWorkspaces is followed through two next tokens and stops on the last page', async () => {
  const pages = {undefined: {workspaces: [{workspaceId: 'ws-1'}], nextToken: 'a'}, a: {workspaces: [{workspaceId: 'ws-2'}], nextToken: 'b'}, b: {workspaces: [{workspaceId: 'ws-3'}]}};
  const asked = [];
  const items = await collectPages(async token => { asked.push(token); return pages[token]; });
  assert.deepEqual(items.map(w => w.workspaceId), ['ws-1', 'ws-2', 'ws-3']);
  assert.deepEqual(asked, [undefined, 'a', 'b']);
  assert.equal(workspacesPath(undefined), '/workspaces');
  assert.equal(workspacesPath('a b'), '/workspaces?nextToken=a%20b');
  await assert.rejects(collectPages(async () => ({workspaces: [], nextToken: 'x'})), /repeated/);
});

test('instant query results become rows for vectors and scalars', () => {
  assert.equal(queryPath('ws-1', 'sum by (job) (up)'), '/workspaces/ws-1/api/v1/query?query=sum%20by%20(job)%20(up)');
  const vector = {status: 'success', data: {resultType: 'vector', result: [{metric: {__name__: 'up', job: 'api', instance: 'a'}, value: [1, '1']}]}};
  assert.deepEqual(queryRows(vector), [{key: 'up{instance="a", job="api"}', series: 'up{instance="a", job="api"}', value: '1'}]);
  assert.deepEqual(queryRows({data: {resultType: 'scalar', result: [1, '7']}}), [{key: 'scalar', series: '(scalar)', value: '7'}]);
  assert.deepEqual(queryRows({}), []);
});

test('alerts list their name, other labels, state and start', () => {
  const body = {data: {alerts: [{labels: {alertname: 'TargetDown', job: 'api'}, state: 'firing', activeAt: '2026-11-06T12:01:00Z', value: '0e+00'}]}};
  assert.deepEqual(alertRows(body), [{key: '{"alertname":"TargetDown","job":"api"}', name: 'TargetDown', labels: '{job="api"}', state: 'firing', activeAt: '2026-11-06T12:01:00Z', value: '0e+00'}]);
  assert.deepEqual(alertRows({}), []);
  assert.equal(errorText(404, {message: 'missing'}), 'missing');
  assert.equal(errorText(400, {error: 'bad'}), 'bad');
  assert.equal(errorText(500, {}), 'HTTP 500');
});

const described = text => ({alertManagerDefinition: {data: encodeDefinition(text), modifiedAt: 1793966400}});

test('switching to a workspace whose Describe is denied shows nothing of the previous one and cannot save', () => {
  let state = describeResult(selectWorkspace('ws-a'), 'ws-a', 200, described('alertmanager_config: A\n'));
  state = queryResult(state, 'ws-a', 200, {data: {resultType: 'scalar', result: [1, '7']}});
  state = alertsResult(state, 'ws-a', 200, {data: {alerts: [{labels: {alertname: 'A'}, state: 'firing'}]}});
  assert.equal(state.draft, 'alertmanager_config: A\n');
  assert.equal(canSave(state), true);
  assert.equal(canDelete(state), true);
  state = selectWorkspace('ws-b');
  // Until B answers, nothing can be saved or deleted.
  assert.equal(canSave({...state, draft: 'typed'}), false);
  state = describeResult(state, 'ws-b', 403, {message: 'IAM evaluation: explicit-deny'});
  assert.equal(state.workspace, 'ws-b');
  assert.equal(state.draft, '');
  assert.equal(state.definition, null);
  assert.deepEqual(state.rows, []);
  assert.deepEqual(state.alerts, []);
  assert.equal(state.definitionError, 'IAM evaluation: explicit-deny');
  assert.equal(canSave({...state, draft: 'typed'}), false);
  assert.equal(canDelete(state), false);
  // A late answer for A does not bring A back.
  assert.equal(describeResult(state, 'ws-a', 200, described('alertmanager_config: A\n')), state);
});

test('a missing definition can be created, a stored one updated or deleted, and unreadable data is an error', () => {
  const absent = describeResult(selectWorkspace('ws-b'), 'ws-b', 404, {message: 'none'});
  assert.equal(absent.definitionStatus, 'absent');
  assert.equal(canSave(absent), false);
  assert.equal(canSave({...absent, draft: 'alertmanager_config: x'}), true);
  assert.equal(canDelete(absent), false);
  const broken = describeResult(selectWorkspace('ws-b'), 'ws-b', 200, {alertManagerDefinition: {data: '/w=='}});
  assert.equal(broken.definitionStatus, 'error');
  assert.equal(canSave({...broken, draft: 'x'}), false);
  assert.equal(selectWorkspace('').definitionStatus, 'none');
  assert.equal(canSave({...selectWorkspace(''), draft: 'x'}), false);
});

test('a failed query or alert read clears that section and keeps the other', () => {
  let state = selectWorkspace('ws-a');
  state = queryResult(state, 'ws-a', 200, {data: {resultType: 'scalar', result: [1, '7']}});
  state = alertsResult(state, 'ws-a', 200, {data: {alerts: [{labels: {alertname: 'A'}, state: 'firing'}]}});
  const failedQuery = queryResult(state, 'ws-a', 400, {status: 'error', error: 'bad query'});
  assert.deepEqual(failedQuery.rows, []);
  assert.equal(failedQuery.queryError, 'bad query');
  assert.equal(failedQuery.alerts.length, 1);
  const failedAlerts = alertsResult(state, 'ws-a', 403, {message: 'denied'});
  assert.deepEqual(failedAlerts.alerts, []);
  assert.equal(failedAlerts.alertsError, 'denied');
  assert.equal(failedAlerts.rows.length, 1);
  assert.equal(queryResult(state, 'ws-b', 200, {}), state);
  assert.equal(alertsResult(state, 'ws-b', 200, {}), state);
});

test('a refusal thrown by the shared request function keeps its status, so a missing definition is not an error', () => {
  const answer = failureAnswer(Error('404: The workspace has no alert manager definition.'));
  assert.deepEqual(answer, {status: 404, ok: false, body: {message: 'The workspace has no alert manager definition.'}});
  assert.equal(describeResult(selectWorkspace('ws-a'), 'ws-a', answer.status, answer.body).definitionStatus, 'absent');
  const denied = failureAnswer(Error('403: IAM evaluation: explicit-deny'));
  assert.equal(describeResult(selectWorkspace('ws-a'), 'ws-a', denied.status, denied.body).definitionError, 'IAM evaluation: explicit-deny');
  const aborted = Object.assign(Error('aborted'), {name: 'AbortError'});
  assert.throws(() => failureAnswer(aborted), /aborted/);
});

test('a Region change aborts the earlier list and only the latest Region may update the panel', async () => {
  const pending = [];
  const request = (path, init) => new Promise((resolve, reject) => {
    pending.push({path, init, resolve: body => resolve({ok: true, status: 200, text: async () => JSON.stringify(body)})});
    init.signal.addEventListener('abort', () => reject(Object.assign(Error('aborted'), {name: 'AbortError'})));
  });
  const regions = regionSession();
  const east = regions.begin('us-east-1');
  const eastList = listWorkspaces(request, east.region, east.controller.signal);
  assert.equal(pending[0].init.headers['X-Simulator-Region'], 'us-east-1');
  const tokyo = regions.begin('ap-northeast-1');
  assert.equal(east.controller.signal.aborted, true);
  assert.equal(regions.isCurrent(east), false);
  await assert.rejects(eastList, {name: 'AbortError'});
  const tokyoList = listWorkspaces(request, tokyo.region, tokyo.controller.signal);
  assert.equal(pending[1].init.headers['X-Simulator-Region'], 'ap-northeast-1');
  pending[1].resolve({workspaces: [{workspaceId: 'ws-tokyo'}]});
  assert.deepEqual((await tokyoList).map(w => w.workspaceId), ['ws-tokyo']);
  assert.equal(regions.isCurrent(tokyo), true);
  // A list that finished for an earlier Region is never current again.
  pending[0].resolve({workspaces: [{workspaceId: 'ws-east'}]});
  assert.equal(regions.isCurrent(east), false);
  regions.end();
  assert.equal(regions.isCurrent(tokyo), false);
});

test('a refused list shows the service message', async () => {
  const thrown = async () => { throw Error('403: IAM evaluation: explicit-deny'); };
  await assert.rejects(listWorkspaces(thrown, 'us-east-1', new AbortController().signal), /^Error: IAM evaluation: explicit-deny$/);
  const answered = async () => ({ok: false, status: 500, text: async () => '{"message":"broken"}'});
  await assert.rejects(listWorkspaces(answered, 'us-east-1', new AbortController().signal), /broken/);
});
