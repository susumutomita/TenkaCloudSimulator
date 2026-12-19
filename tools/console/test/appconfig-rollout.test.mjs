import assert from 'node:assert/strict';
import test from 'node:test';
import {pagedPath,
  createVersionRequest, deploymentRows, deploymentsRequest, eventLogRows, formatPercentage, hostedVersionRows,
  startDeploymentRequest, stopDeploymentRequest, validateRequest, validationRows,
} from '../src/appconfig-rollout.mjs';

test('percentage is clamped, rounded to one decimal and dashed when absent', () => {
  assert.equal(formatPercentage(33.333), '33.3%');
  assert.equal(formatPercentage(150), '100%');
  assert.equal(formatPercentage(-1), '0%');
  assert.equal(formatPercentage(undefined), '-');
  assert.equal(formatPercentage('abc'), '-');
});

test('a failed validation body becomes violation rows and other bodies yield none', () => {
  const body = {Details: {InvalidConfiguration: [{Constraint: 'type: number', Location: '#/rate', Reason: 'bad', Type: 'JSON_SCHEMA', Value: 'x'}]}};
  assert.deepEqual(validationRows(body), [{constraint: 'type: number', location: '#/rate', reason: 'bad', type: 'JSON_SCHEMA', value: 'x'}]);
  assert.equal(validationRows({Message: 'nope'}), null);
  assert.equal(validationRows(null), null);
});

test('create version request sends raw content with content type and optional headers only', () => {
  const r = createVersionRequest('app1', 'prof1', {content: '{"a":1}', contentType: 'application/json', label: 'v1', description: ''});
  assert.equal(r.path, '/applications/app1/configurationprofiles/prof1/hostedconfigurationversions');
  assert.equal(r.method, 'POST');
  assert.deepEqual(r.headers, {'Content-Type': 'application/json', VersionLabel: 'v1'});
  assert.equal(r.body, '{"a":1}');
});

test('validate, start and stop requests use the documented routes', () => {
  assert.equal(validateRequest('a', 'p', 3).path, '/applications/a/configurationprofiles/p/validators?configuration_version=3');
  const start = startDeploymentRequest('a', 'e', {strategy: 's', profile: 'p', version: 2, description: ''});
  assert.equal(start.path, '/applications/a/environments/e/deployments');
  assert.deepEqual(JSON.parse(start.body), {DeploymentStrategyId: 's', ConfigurationProfileId: 'p', ConfigurationVersion: '2'});
  assert.deepEqual(stopDeploymentRequest('a', 'e', 4, true).headers, {'Allow-Revert': 'true'});
  assert.deepEqual(stopDeploymentRequest('a', 'e', 4, false).headers, {});
  assert.equal(stopDeploymentRequest('a', 'e', 4, false).method, 'DELETE');
  assert.equal(deploymentsRequest('a', 'e').method, 'GET');
});

test('rows are sorted newest first and event logs are flattened', () => {
  assert.deepEqual(hostedVersionRows([{VersionNumber: 1}, {VersionNumber: 2, VersionLabel: 'x'}]).map(r => r.version), [2, 1]);
  const rows = deploymentRows([{DeploymentNumber: 1, State: 'COMPLETE', PercentageComplete: 100}, {DeploymentNumber: 2, State: 'DEPLOYING', PercentageComplete: 20.04}]);
  assert.deepEqual(rows.map(r => [r.number, r.percentage]), [[2, '20%'], [1, '100%']]);
  assert.equal(eventLogRows({EventLog: [{EventType: 'DEPLOYMENT_STARTED', TriggeredBy: 'USER', OccurredAt: '2026-01-01T00:00:00Z'}]})[0].occurredAt, '2026-01-01T00:00:00.000Z');
  assert.deepEqual(eventLogRows({}), []);
});

test('pagedPath appends the continuation token to a listing path', () => {
  assert.equal(pagedPath('/a?max_results=50', ''), '/a?max_results=50');
  assert.equal(pagedPath('/a?max_results=50', 'x y'), '/a?max_results=50&next_token=x%20y');
  assert.equal(pagedPath('/a', 't'), '/a?next_token=t');
});
