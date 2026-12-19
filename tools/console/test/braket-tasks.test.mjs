import test from 'node:test';
import assert from 'node:assert/strict';
import {MAX_PAGES, SV1, deviceSummary, headers, isoTime, parseBody, searchAll, taskRows} from '../src/braket-tasks.mjs';

test('the task search follows nextToken twice and starts without a token', async () => {
  const pages = {'': {quantumTasks: [{quantumTaskArn: 'a'}], nextToken: 't1'}, t1: {quantumTasks: [{quantumTaskArn: 'b'}], nextToken: 't2'}, t2: {quantumTasks: [{quantumTaskArn: 'c'}]}};
  const seen = [];
  const out = await searchAll(async input => {seen.push(input); return pages[input.nextToken || ''];});
  assert.deepEqual(out.rows.map(r => r.quantumTaskArn), ['a', 'b', 'c']);
  assert.deepEqual(seen, [{filters: []}, {filters: [], nextToken: 't1'}, {filters: [], nextToken: 't2'}]);
  assert.equal(out.complete, true);
});

test('an empty body is an empty complete list and a repeated token stops the walk', async () => {
  assert.deepEqual(await searchAll(async () => parseBody(204, '')), {rows: [], complete: true});
  assert.deepEqual(await searchAll(async () => parseBody(200, '   ')), {rows: [], complete: true});
  assert.equal((await searchAll(async () => ({quantumTasks: [{}], nextToken: 'same'}))).complete, false);
  let n = 0;
  const endless = await searchAll(async () => ({quantumTasks: [], nextToken: 'n' + n++}));
  assert.equal(endless.complete, false);
  assert.equal(n, MAX_PAGES);
});

test('errors carry the modeled message and requests name the service and Region', () => {
  assert.throws(() => parseBody(404, '{"message":"The device was not found."}'), /The device was not found/);
  assert.throws(() => parseBody(502, '<html>'), /HTTP 502/);
  assert.deepEqual(headers('us-west-2'), {'Content-Type': 'application/json', 'X-Simulator-Service': 'braket', 'X-Simulator-Region': 'us-west-2'});
});

test('the device summary reads the capabilities and tolerates a broken document', () => {
  const summary = deviceSummary({deviceName: 'SV1', providerName: 'Amazon Braket', deviceStatus: 'ONLINE', deviceCapabilities: JSON.stringify({
    action: {'braket.ir.openqasm.program': {supportedOperations: ['cnot', 'h']}}, paradigm: {qubitCount: 12}, service: {shotsRange: [1, 50000]}})});
  assert.deepEqual(summary, {name: 'SV1', provider: 'Amazon Braket', status: 'ONLINE', qubits: 12, shots: '1 - 50000', gates: 'cnot, h'});
  assert.equal(deviceSummary({deviceCapabilities: '{'}).gates, '');
  assert.equal(SV1, 'arn:aws:braket:::device/quantum-simulator/amazon/sv1');
});

test('task rows show the result file and ISO times', () => {
  const [row] = taskRows([{quantumTaskArn: 'arn:aws:braket:us-east-1:000000000000:quantum-task/abc', status: 'COMPLETED', shots: 10,
    outputS3Bucket: 'amazon-braket-x', outputS3Directory: 'runs/abc', createdAt: '2026-11-06T12:00:00.123Z'}]);
  assert.deepEqual(row, {arn: 'arn:aws:braket:us-east-1:000000000000:quantum-task/abc', id: 'abc', status: 'COMPLETED', shots: 10,
    results: 's3://amazon-braket-x/runs/abc/results.json', created: '2026-11-06T12:00:00.123Z'});
  assert.equal(taskRows([{}])[0].results, '');
  assert.equal(isoTime('not a time'), '');
  assert.equal(isoTime(undefined), '');
});
