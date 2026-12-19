import assert from 'node:assert/strict';
import test from 'node:test';
import {capacityProblem, mwaaEnvironment, mwaaEnvironmentOperations, mwaaWorkerQuota, readEnvironment, updateEnvironment, updateInput} from '../src/mwaa-environment.mjs';

const region = 'us-east-1';
const service = {model: 'mwaa', operations: [...mwaaEnvironmentOperations, 'ListEnvironments']};
const detail = {Name: 'etl', Arn: 'arn:aws:airflow:us-east-1:000000000000:environment/etl', Status: 'CREATING', MinWorkers: 2, MaxWorkers: 4};

test('only an environment of the selected Region with both operations bound gets the panel', () => {
  assert.deepEqual(mwaaEnvironment(service, {kind: 'environment'}, detail, region), {name: 'etl', arn: detail.Arn});
  for (const operation of mwaaEnvironmentOperations)
    assert.equal(mwaaEnvironment({...service, operations: service.operations.filter(name => name !== operation)}, {kind: 'environment'}, detail, region), null, operation);
  assert.equal(mwaaEnvironment({...service, model: 's3'}, {kind: 'environment'}, detail, region), null);
  assert.equal(mwaaEnvironment(service, {kind: 'other'}, detail, region), null);
  assert.equal(mwaaEnvironment(service, {kind: 'environment'}, detail, 'us-west-2'), null);
  assert.equal(mwaaEnvironment(service, {kind: 'environment'}, null, region), null);
  for (const changed of [{Name: 'x'}, {Name: '1etl'}, {Name: 'a/b'}, {Arn: undefined}, {Arn: 'arn:aws:s3:::etl'}, {Arn: 'arn:aws:airflow:us-east-1:12:environment/etl'}])
    assert.equal(mwaaEnvironment(service, {kind: 'environment'}, {...detail, ...changed}, region), null, JSON.stringify(changed));
});

test('a worker range is refused when it is empty, not whole, above the quota or inverted against the stored value', () => {
  assert.equal(capacityProblem('', '', detail), 'empty');
  assert.equal(capacityProblem('3', '', detail), '');
  assert.equal(capacityProblem('', '4', detail), '');
  assert.equal(capacityProblem('', '1', detail), 'range');
  assert.equal(capacityProblem('5', '', detail), 'range');
  assert.equal(capacityProblem('5', '9', detail), '');
  assert.equal(capacityProblem('0', '', detail), 'integer');
  assert.equal(capacityProblem('1.5', '', detail), 'integer');
  assert.equal(capacityProblem('-1', '', detail), 'integer');
  assert.equal(capacityProblem('abc', '', detail), 'integer');
  assert.equal(capacityProblem('', String(mwaaWorkerQuota), detail), '');
  assert.equal(capacityProblem('', String(mwaaWorkerQuota + 1), detail), 'quota');
  assert.equal(capacityProblem('1', '2', {}), '');
});

test('an update carries only the members the form supplied', () => {
  assert.deepEqual(updateInput('etl', '2', '', ''), {MinWorkers: 2});
  assert.deepEqual(updateInput('etl', '', '8', 'GRACEFUL'), {MaxWorkers: 8, WorkerReplacementStrategy: 'GRACEFUL'});
  assert.throws(() => updateInput('etl', '', '8', 'SOON'), /Unknown worker replacement strategy/);
});

function recorder(...answers) {
  const calls = [];
  const request = async (path, options) => {
    calls.push({path, ...options});
    const answer = answers.shift();
    if (!answer) throw Error('unexpected request ' + path);
    return {ok: answer.status < 400, status: answer.status, text: async () => answer.text};
  };
  return {request, calls};
}

test('an update answered with an empty body is followed by a read of the stored environment', async () => {
  for (const status of [200, 204]) {
    const {request, calls} = recorder({status, text: ''}, {status: 200, text: JSON.stringify({Environment: detail})});
    const latest = await updateEnvironment(request, region, 'etl', {MaxWorkers: 4}, undefined);
    assert.deepEqual(latest, detail);
    assert.equal(calls[0].method, 'PATCH'); assert.equal(calls[0].path, '/environments/etl');
    assert.equal(calls[0].body, '{"MaxWorkers":4}');
    assert.equal(calls[0].headers['X-Simulator-Service'], 'airflow'); assert.equal(calls[0].headers['X-Simulator-Region'], region);
    assert.equal(calls[1].method, 'GET'); assert.equal(calls[1].body, undefined);
  }
});

test('an error is shown as the service reported it and nothing is read afterwards', async () => {
  const {request, calls} = recorder({status: 400, text: JSON.stringify({message: 'MaxWorkers must not exceed the default quota of 25.'})});
  await assert.rejects(updateEnvironment(request, region, 'etl', {MaxWorkers: 26}), /default quota of 25/);
  assert.equal(calls.length, 1);
  await assert.rejects(updateEnvironment(recorder({status: 500, text: ''}).request, region, 'etl', {}), /HTTP 500/);
  await assert.rejects(updateEnvironment(recorder({status: 200, text: 'not json'}).request, region, 'etl', {}), /unreadable/);
});

test('a read of another environment or an unknown status is refused', async () => {
  await assert.rejects(readEnvironment(recorder({status: 200, text: JSON.stringify({Environment: {...detail, Name: 'other'}})}).request, region, 'etl'), /Invalid MWAA environment/);
  await assert.rejects(readEnvironment(recorder({status: 200, text: JSON.stringify({Environment: {...detail, Status: 'RUNNING'}})}).request, region, 'etl'), /Invalid MWAA environment/);
  await assert.rejects(readEnvironment(recorder({status: 200, text: '{}'}).request, region, 'etl'), /Invalid MWAA environment/);
  await assert.rejects(readEnvironment(recorder().request, region, '../x'), /Invalid environment name/);
});
