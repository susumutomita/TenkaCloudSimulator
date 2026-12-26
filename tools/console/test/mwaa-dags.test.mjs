import assert from 'node:assert/strict';
import test from 'node:test';
import {airflow, airflowPages, indicator, newRunId, pathLimit, runBody, runIdRoom, runProblem, runsPath, schedule, taskEnded, tasksPath} from '../src/mwaa-dags.mjs';

test('a call goes through InvokeRestApi of the environment', async () => {
  const calls = [];
  const request = async (...call) => { calls.push(call); return {json: async () => ({RestApiStatusCode: 200, RestApiResponse: {dag_id: 'etl', is_paused: false}})}; };
  assert.deepEqual(await airflow(request, 'eu-west-1', 'team-a', {method: 'PATCH', path: '/dags/etl', body: {is_paused: false}}), {dag_id: 'etl', is_paused: false});
  const [[path, {method, headers, body}]] = calls;
  assert.deepEqual([path, method, headers['X-Simulator-Service'], headers['X-Simulator-Region']], ['/restapi/team-a', 'POST', 'airflow', 'eu-west-1']);
  assert.deepEqual(JSON.parse(body), {Method: 'PATCH', Path: '/dags/etl', Body: {is_paused: false}});
});

test('a page of Airflow begins at an offset', async () => {
  const all = [1, 2, 3, 4, 5], calls = [];
  const send = async call => { calls.push(call); return {dag_runs: all.slice(call.query.offset, call.query.offset + call.query.limit), total_entries: all.length}; };
  const read = airflowPages(send, runsPath('etl'), 'dag_runs', 2, {order_by: '-id'});
  assert.deepEqual(await read(), {items: [1, 2], next: 2});
  assert.deepEqual(await read(4), {items: [5], next: undefined});
  // Runs that were deleted meanwhile leave an empty page and no further one.
  assert.deepEqual(await read(6), {items: [], next: undefined});
  assert.deepEqual(calls[0], {path: '/dags/etl/dagRuns', query: {order_by: '-id', limit: 2, offset: 0}});
});

test('the ID of a run leaves room for the path to its tasks', () => {
  const room = runIdRoom('report'), id = 'x'.repeat(room);
  assert.equal(tasksPath('report', id).length, pathLimit);
  assert.equal(tasksPath('report', 'manual__2026-12-26T10:00:00+00:00'), '/dags/report/dagRuns/manual__2026-12-26T10:00:00+00:00/taskInstances');
  assert.equal(runIdRoom('d'.repeat(80)), 0);
  assert.ok(newRunId(Date.UTC(2026, 11, 26)).length <= 8 && runProblem(newRunId(Date.now()), '') === '');
});

test('a run is checked before it is sent', () => {
  assert.deepEqual([['', ''], ['a b', ''], ['scheduled__1', ''], ['r1', '{'], ['r1', '[1]'], ['r1', 'null'], ['r1', ' '], ['r1', '{"day": 3}']].map(it => runProblem(...it)), ['id', 'id', 'reserved', 'conf', 'conf', 'conf', '', '']);
  assert.deepEqual([runBody('r1', ''), runBody('r1', '{"day": 3}')], [{dag_run_id: 'r1'}, {dag_run_id: 'r1', conf: {day: 3}}]);
});

test('schedules and states have a text', () => {
  const texts = [{schedule_interval: {__type: 'CronExpression', value: '@daily'}}, {schedule_interval: {__type: 'TimeDelta', days: 1, seconds: 30}}, {schedule_interval: null, timetable_description: 'Never, external triggers only'}, {}].map(schedule);
  assert.deepEqual(texts, ['@daily', '1 d 30 s', 'Never, external triggers only', '—']);
  assert.deepEqual(['success', 'upstream_failed', 'running', null].map(indicator), ['success', 'error', 'in-progress', 'pending']);
  assert.deepEqual([null, 'up_for_retry', 'skipped'].map(state => taskEnded({state})), [false, false, true]);
});
