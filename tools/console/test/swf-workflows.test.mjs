import test from 'node:test';
import assert from 'node:assert/strict';
import {collectPages, domainRows, executionRows, formatTime, parseBody, startInput, startProblem, targetFor, validName, validRetention} from '../src/swf-workflows.mjs';

test('the signed JSON target names the SimpleWorkflowService operation', () => {
  assert.equal(targetFor('ListDomains'), 'SimpleWorkflowService.ListDomains');
});

test('an empty or 204 body is an empty object and other bodies are parsed', () => {
  assert.deepEqual([parseBody(''), parseBody('  \n'), parseBody(undefined), parseBody('{"runId":"r"}')], [{}, {}, {}, {runId: 'r'}]);
  assert.throws(() => parseBody('{'));
});

test('names follow the documented SWF rule', () => {
  for (const good of ['order', 'a b', 'ü', 'x'.repeat(256)]) assert.equal(validName(good), true, good);
  for (const bad of ['', 'arn', 'a:b', 'a/b', 'a|b', 'a\u0001b', 'a\u007fb', 'x'.repeat(257)]) assert.equal(validName(bad), false, bad);
});

test('retention is NONE or at most 90 whole days', () => {
  for (const good of ['NONE', '0', '7', ' 90 ']) assert.equal(validRetention(good), true, good);
  for (const bad of ['', '91', '-1', '1.5', 'none', '123456789']) assert.equal(validRetention(bad), false, bad);
});

test('paging keeps the first request tokenless, sends each returned token next and reports a long list as truncated', async () => {
  const seen = [];
  const pages = {undefined: {items: [1, 2], nextPageToken: 'a'}, a: {items: [3], nextPageToken: 'b'}, b: {items: [4]}};
  const done = await collectPages(async token => { seen.push(token); return pages[token]; }, page => page.items);
  assert.deepEqual(seen, [undefined, 'a', 'b']);
  assert.deepEqual(done, {items: [1, 2, 3, 4], truncated: false});
  let calls = 0;
  const endless = await collectPages(async () => { calls++; return {items: [calls], nextPageToken: 't' + calls}; }, page => page.items);
  assert.equal(endless.truncated, true);
  assert.equal(endless.items.length, 50);
});

test('domains are listed by name with status, description and ARN', () => {
  const rows = domainRows([{name: 'b', status: 'DEPRECATED', arn: 'arn:b'}, {name: 'a', status: 'REGISTERED', description: 'd'}]);
  assert.deepEqual(rows.map(r => [r.name, r.status, r.description, r.arn]), [['a', 'REGISTERED', 'd', ''], ['b', 'DEPRECATED', '', 'arn:b']]);
});

test('open executions precede closed ones and each group is newest first', () => {
  const info = (id, run, start, status, close) => ({execution: {workflowId: id, runId: run}, workflowType: {name: 'wf', version: '1'},
    executionStatus: status, closeStatus: close, startTimestamp: start, closeTimestamp: close ? start + 5 : undefined});
  const rows = executionRows([info('o1', 'r', 10, 'OPEN'), info('o2', 'r', 20, 'OPEN')], [info('c1', 'r', 30, 'CLOSED', 'COMPLETED'), info('c2', 'r', 40, 'CLOSED', 'FAILED')]);
  assert.deepEqual(rows.map(r => r.workflowId), ['o2', 'o1', 'c2', 'c1']);
  assert.deepEqual([rows[0].closeStatus, rows[2].closeStatus, rows[2].closed], ['', 'FAILED', 45]);
});

test('a start request trims identifiers, omits empty input and names the first invalid field', () => {
  const form = {workflowId: ' w1 ', typeName: ' wf ', typeVersion: '1', input: ''};
  assert.deepEqual(startInput('d', form), {domain: 'd', workflowId: 'w1', workflowType: {name: 'wf', version: '1'}});
  assert.equal(startInput('d', {...form, input: '{"a":1}'}).input, '{"a":1}');
  assert.equal(startProblem(form), '');
  assert.deepEqual([startProblem({...form, workflowId: 'a/b'}), startProblem({...form, typeName: ''}), startProblem({...form, typeVersion: 'arn'})], ['workflowId', 'typeName', 'typeVersion']);
});

test('timestamps are epoch seconds rendered in UTC and an absent time is blank', () => {
  assert.equal(formatTime(Date.UTC(2026, 10, 6, 12) / 1000), '2026-11-06T12:00:00.000Z');
  assert.equal(formatTime(0), '');
});
