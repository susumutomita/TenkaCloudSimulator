import test from 'node:test';
import assert from 'node:assert/strict';
import {alertRows, collectPages, decodeDefinition, encodeDefinition, errorText, parseBody, queryPath, queryRows, workspacesPath} from '../src/amp-workspace.mjs';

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
