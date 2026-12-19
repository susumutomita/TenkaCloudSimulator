import test from 'node:test';
import assert from 'node:assert/strict';
import {actionRows, collectPages, experimentRows, fisCall, formatTime, latestSelection, listExperiments, listTemplates, loadDetail, parseBody, startBody, statusType, stoppable, targetRows, templateOptions} from '../src/fis-experiments.mjs';

const reply = (status, text) => ({ok: status >= 200 && status < 300, status, text: async () => text});

test('a request names the fis service and Region, sends JSON only with a body and reports the service message', async () => {
  const seen = [];
  const request = async (path, options) => { seen.push([path, options]); return reply(200, '{"experiment":{"id":"EXP1"}}'); };
  assert.deepEqual(await fisCall(request, 'ap-northeast-1', 'POST', '/experiments', {clientToken: 't'}), {experiment: {id: 'EXP1'}});
  await fisCall(request, 'us-east-1', 'GET', '/experiments');
  assert.deepEqual(seen[0][1].headers, {'X-Simulator-Service': 'fis', 'X-Simulator-Region': 'ap-northeast-1', 'Content-Type': 'application/json'});
  assert.equal(seen[0][1].body, '{"clientToken":"t"}');
  assert.deepEqual(seen[1][1].headers, {'X-Simulator-Service': 'fis', 'X-Simulator-Region': 'us-east-1'});
  assert.equal('body' in seen[1][1], false);
  await assert.rejects(fisCall(async () => reply(402, '{"message":"At most 5 experiments may be active in a Region."}'), 'us-east-1', 'POST', '/experiments', {}), /At most 5 experiments/);
  await assert.rejects(fisCall(async () => reply(502, '<html>'), 'us-east-1', 'GET', '/experiments'), /HTTP 502/);
  await assert.rejects(fisCall(async () => reply(200, '{'), 'us-east-1', 'GET', '/experiments'));
});

test('an empty or 204 body is an empty object', async () => {
  assert.deepEqual([parseBody(''), parseBody(' \n'), parseBody(undefined)], [{}, {}, {}]);
  assert.deepEqual(await fisCall(async () => reply(204, ''), 'us-east-1', 'DELETE', '/tags/x'), {});
});

test('paging keeps the first request tokenless, sends each returned token next and reports a long list as truncated', async () => {
  const seen = [];
  const pages = {undefined: {items: [1], nextToken: 'a'}, a: {items: [2], nextToken: 'b'}, b: {items: [3]}};
  const done = await collectPages(async token => { seen.push(token); return pages[token]; }, page => page.items);
  assert.deepEqual(seen, [undefined, 'a', 'b']);
  assert.deepEqual(done, {items: [1, 2, 3], truncated: false});
  let calls = 0;
  const endless = await collectPages(async () => { calls++; return {items: [calls], nextToken: 't' + calls}; }, page => page.items);
  assert.deepEqual([endless.truncated, endless.items.length], [true, 50]);
});

test('the experiment and template lists call the native list operations and follow nextToken twice', async () => {
  const paths = [];
  const call = async (method, path) => {
    paths.push(method + ' ' + path);
    if (path === '/experiments') return {experiments: [{id: 'EXP1'}], nextToken: 'p 2'};
    if (path === '/experiments?nextToken=p%202') return {experiments: [{id: 'EXP2'}], nextToken: 'p3'};
    if (path === '/experiments?nextToken=p3') return {experiments: [{id: 'EXP3'}]};
    if (path === '/experimentTemplates') return {experimentTemplates: [{id: 'EXT1'}], nextToken: 'q'};
    return {experimentTemplates: [{id: 'EXT2'}]};
  };
  assert.deepEqual((await listExperiments(call)).items.map(e => e.id), ['EXP1', 'EXP2', 'EXP3']);
  assert.deepEqual((await listTemplates(call)).items.map(e => e.id), ['EXT1', 'EXT2']);
  assert.deepEqual(paths, ['GET /experiments', 'GET /experiments?nextToken=p%202', 'GET /experiments?nextToken=p3', 'GET /experimentTemplates', 'GET /experimentTemplates?nextToken=q']);
});

test('the detail reads the experiment and every page of its resolved targets', async () => {
  const paths = [];
  const call = async (method, path) => {
    paths.push(path);
    if (path === '/experiments/EXP%2F1') return {experiment: {id: 'EXP/1'}};
    if (path.endsWith('/resolvedTargets')) return {resolvedTargets: [{targetName: 'a'}], nextToken: 'n'};
    return {resolvedTargets: [{targetName: 'b'}]};
  };
  const detail = await loadDetail(call, 'EXP/1');
  assert.deepEqual([detail.id, detail.experiment.id, detail.targets.map(t => t.targetName), detail.truncated], ['EXP/1', 'EXP/1', ['a', 'b'], false]);
  assert.deepEqual(paths, ['/experiments/EXP%2F1', '/experiments/EXP%2F1/resolvedTargets', '/experiments/EXP%2F1/resolvedTargets?nextToken=n']);
});

test('a detail that resolves after the selection changed is dropped and its request aborted', async () => {
  const selection = latestSelection();
  const gates = {};
  const call = (method, path, body, signal) => new Promise(resolve => { gates[path] = {resolve, signal}; });
  const shown = [];
  const open = async id => {
    const ticket = selection.begin(id);
    const loading = loadDetail(call, id, ticket.signal);
    const loaded = await loading;
    if (ticket.current()) shown.push(loaded.id);
  };
  const first = open('EXP1');
  const second = open('EXP2');
  assert.equal(gates['/experiments/EXP1'].signal.aborted, true);
  assert.equal(gates['/experiments/EXP2'].signal.aborted, false);
  // The newer selection answers first, the older one last.
  gates['/experiments/EXP2'].resolve({experiment: {id: 'EXP2', state: {status: 'running'}}});
  await new Promise(resolve => setImmediate(resolve));
  gates['/experiments/EXP2/resolvedTargets'].resolve({resolvedTargets: []});
  await second;
  gates['/experiments/EXP1'].resolve({experiment: {id: 'EXP1', state: {status: 'running'}}});
  await new Promise(resolve => setImmediate(resolve));
  gates['/experiments/EXP1/resolvedTargets'].resolve({resolvedTargets: []});
  await first;
  assert.deepEqual(shown, ['EXP2']);
  const ticket = selection.begin('EXP3');
  selection.cancel();
  assert.deepEqual([ticket.signal.aborted, ticket.current()], [true, false]);
});

test('stop is offered only for a running experiment whose loaded detail belongs to the selection', () => {
  const detail = (id, status) => ({id, experiment: {id, state: {status}}});
  assert.equal(stoppable('EXP1', detail('EXP1', 'running')), true);
  assert.equal(stoppable('EXP2', detail('EXP1', 'running')), false);
  assert.equal(stoppable('EXP1', {id: 'EXP1', experiment: {id: 'EXP2', state: {status: 'running'}}}), false);
  for (const status of ['completed', 'stopped', 'failed', undefined]) assert.equal(stoppable('EXP1', detail('EXP1', status)), false, String(status));
  assert.equal(stoppable('EXP1', null), false);
  assert.equal(stoppable('', detail('', 'running')), false);
});

test('experiments are listed newest first with status, template and actions mode', () => {
  const rows = experimentRows([{id: 'EXPa', experimentTemplateId: 'EXT1', state: {status: 'completed', reason: 'Experiment completed.'}, creationTime: 10, experimentOptions: {actionsMode: 'run-all'}},
    {id: 'EXPc', creationTime: 20.5}, {id: 'EXPb', creationTime: 20.5, state: {status: 'running'}}]);
  assert.deepEqual(rows.map(r => r.id), ['EXPb', 'EXPc', 'EXPa']);
  assert.deepEqual(rows[2], {id: 'EXPa', template: 'EXT1', status: 'completed', reason: 'Experiment completed.', mode: 'run-all', created: 10});
  assert.deepEqual([rows[1].status, rows[1].template, rows[1].mode], ['', '', '']);
});

test('actions and resolved targets are rendered from the official members', () => {
  const rows = actionRows({actions: {b: {actionId: 'aws:fis:wait', parameters: {duration: 'PT1M'}, startAfter: ['a', 'c'], state: {status: 'pending', reason: 'Initial state'}},
    a: {actionId: 'aws:kinesis:stream-provisioned-throughput-exception', state: {status: 'completed'}, startTime: 5, endTime: 65}}});
  assert.deepEqual(rows.map(r => [r.name, r.status, r.duration, r.after, r.started, r.ended]), [['a', 'completed', '', '', 5, 65], ['b', 'pending', 'PT1M', 'a, c', 0, 0]]);
  assert.deepEqual(actionRows(null), []);
  assert.deepEqual(targetRows([{targetName: 's', resourceType: 'aws:kinesis:stream', targetInformation: {arn: 'arn:x'}}, {targetName: 's'}]),
    [{key: '0:s', name: 's', type: 'aws:kinesis:stream', arn: 'arn:x'}, {key: '1:s', name: 's', type: '', arn: ''}]);
});

test('templates are offered by identifier and a start request carries the token and the preview mode', () => {
  assert.deepEqual(templateOptions([{id: 'EXTb'}, {id: 'EXTa', description: 'd'}]), [{value: 'EXTa', label: 'EXTa', description: 'd'}, {value: 'EXTb', label: 'EXTb', description: ''}]);
  assert.deepEqual(startBody('EXT1', false, 'tok'), {clientToken: 'tok', experimentTemplateId: 'EXT1'});
  assert.deepEqual(startBody('EXT1', true, 'tok'), {clientToken: 'tok', experimentTemplateId: 'EXT1', experimentOptions: {actionsMode: 'skip-all'}});
});

test('timestamps are epoch seconds with milliseconds rendered in UTC and each state has an indicator', () => {
  assert.equal(formatTime(Date.UTC(2026, 10, 6, 12, 0, 0, 123) / 1000), '2026-11-06T12:00:00.123Z');
  assert.equal(formatTime(0), '');
  assert.deepEqual(['running', 'completed', 'stopped', 'failed', 'pending', 'cancelled', 'skipped', 'other'].map(statusType),
    ['in-progress', 'success', 'stopped', 'error', 'pending', 'stopped', 'info', 'info']);
});
