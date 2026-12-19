import assert from 'node:assert/strict';
import test from 'node:test';
import {call, environment, eventsOf, errorMessage, healthType, listEnvironments, listEvents, parseXML, queryForm, severityType, MAX_PAGES} from '../src/beanstalk-environments.mjs';

const NS = 'xmlns="http://elasticbeanstalk.amazonaws.com/docs/2010-12-01/"';
const env = (name, status = 'Ready', health = 'Red') => `<member><EnvironmentName>${name}</EnvironmentName><EnvironmentId>e-${name}</EnvironmentId><ApplicationName>shop</ApplicationName><Status>${status}</Status><Health>${health}</Health><Description>a &amp; b</Description></member>`;
const reply = (body, status = 200) => ({ok: status < 400, status, text: async () => body});
const result = (action, inner) => `<?xml version="1.0" encoding="UTF-8"?>\n<${action}Response ${NS}><${action}Result>${inner}</${action}Result></${action}Response>`;

test('queryForm sends lists as member entries and omits empty values', () => {
  const form = new URLSearchParams(queryForm('CreateEnvironment', {ApplicationName: 'shop', Tags: [{Key: 'a', Value: 'b'}], VersionLabel: '', Skip: undefined}));
  assert.equal(form.get('Action'), 'CreateEnvironment');
  assert.equal(form.get('Version'), '2010-12-01');
  assert.equal(form.get('Tags.member.1.Key'), 'a');
  assert.equal(form.has('VersionLabel'), false);
  assert.equal(form.has('Skip'), false);
});

test('parseXML reads entities, a byte-order mark and refuses malformed or multiple roots', () => {
  const root = parseXML('﻿' + result('DescribeEnvironments', '<Environments>' + env('one') + '</Environments>'));
  assert.equal(environment(root.children[0].children[0].children[0]).description, 'a & b');
  assert.throws(() => parseXML('<a><b></a>'), /Malformed/);
  assert.throws(() => parseXML('<a/><b/>'), /Malformed/);
  assert.throws(() => parseXML('text before <a/>'), /Malformed/);
});

test('errors show the wire code and message, falling back to the status', () => {
  assert.equal(errorMessage('<ErrorResponse><Error><Type>Sender</Type><Code>InvalidParameterValue</Code><Message>No Environment</Message></Error></ErrorResponse>', 400), 'InvalidParameterValue: No Environment');
  assert.equal(errorMessage('', 500), 'HTTP 500');
  assert.equal(errorMessage('not xml', 502), 'HTTP 502');
});

test('call refuses an empty success body instead of showing an empty list', async () => {
  await assert.rejects(call(async () => reply(''), 'us-east-1', 'DescribeEnvironments', {}), /empty response/);
  await assert.rejects(call(async () => ({ok: true, status: 204, text: async () => ''}), 'us-east-1', 'TerminateEnvironment', {}), /empty response/);
  await assert.rejects(call(async () => reply(result('Other', '')), 'us-east-1', 'DescribeEnvironments', {}), /unexpected response/);
  await assert.rejects(call(async () => reply('<ErrorResponse><Error><Code>X</Code><Message>m</Message></Error></ErrorResponse>', 400), 'us-east-1', 'DescribeEnvironments', {}), /X: m/);
});

test('listEnvironments follows NextToken to the end and sends the Region and service headers', async () => {
  const seen = [];
  const request = async (path, options) => {
    const form = new URLSearchParams(options.body);
    seen.push({path, region: options.headers['X-Simulator-Region'], service: options.headers['X-Simulator-Service'], token: form.get('NextToken'), deleted: form.get('IncludeDeleted'), max: form.get('MaxRecords')});
    const pages = {null: result('DescribeEnvironments', '<Environments>' + env('a') + env('b') + '</Environments><NextToken>t1</NextToken>'),
      t1: result('DescribeEnvironments', '<Environments>' + env('c', 'Launching', 'Grey') + '</Environments>')};
    return reply(pages[form.get('NextToken')]);
  };
  const {items, truncated} = await listEnvironments(request, 'ap-northeast-1', true);
  assert.deepEqual(items.map(item => item.name), ['a', 'b', 'c']);
  assert.equal(truncated, false);
  assert.deepEqual(seen.map(item => item.token), [null, 't1']);
  assert.ok(seen.every(item => item.path === '/' && item.region === 'ap-northeast-1' && item.service === 'elasticbeanstalk' && item.deleted === 'true' && item.max === '100'));
});

test('a list that never ends is cut off and reported as truncated', async () => {
  let calls = 0;
  const request = async () => { calls++; return reply(result('DescribeEnvironments', '<Environments>' + env('x') + '</Environments><NextToken>again</NextToken>')); };
  const {items, truncated} = await listEnvironments(request, 'us-east-1', false);
  assert.equal(truncated, true);
  assert.equal(calls, MAX_PAGES);
  assert.equal(items.length, MAX_PAGES);
});

test('an empty environment list is empty, not an error', async () => {
  const {items} = await listEnvironments(async () => reply(result('DescribeEnvironments', '<Environments/>')), 'us-east-1', false);
  assert.deepEqual(items, []);
});

test('events are read for one environment and keep their order and severity', async () => {
  let form;
  const request = async (path, options) => {
    form = new URLSearchParams(options.body);
    return reply(result('DescribeEvents', '<Events><member><EventDate>2026-11-06T12:00:10.000Z</EventDate><Message>Failed to launch environment</Message><Severity>ERROR</Severity></member><member><EventDate>2026-11-06T12:00:00.000Z</EventDate><Message>createEnvironment is starting.</Message><Severity>INFO</Severity><VersionLabel>v1</VersionLabel></member></Events>'));
  };
  const {items} = await listEvents(request, 'us-east-1', 'e-abcdefghij');
  // Two environments can share a name (another application, or after a termination): ask by identifier.
  assert.equal(form.get('EnvironmentId'), 'e-abcdefghij');
  assert.equal(form.has('EnvironmentName'), false);
  assert.deepEqual(items.map(item => item.severity), ['ERROR', 'INFO']);
  assert.equal(items[1].version, 'v1');
});

test('health and severity map to indicator types without calling an unresponsive environment healthy', () => {
  assert.equal(healthType('Red'), 'error');
  assert.equal(healthType('Green'), 'success');
  assert.equal(healthType('Grey'), 'pending');
  assert.equal(healthType(undefined), 'pending');
  assert.equal(severityType('ERROR'), 'error');
  assert.equal(severityType('INFO'), 'info');
});

test('the panel reads the events of the selected row by its identifier, not its name', async () => {
  const asked = [];
  const request = async (path, options) => { asked.push(new URLSearchParams(options.body)); return reply(result('DescribeEvents', '<Events/>')); };
  // Two environments share a name, one per application: each row asks for its own identifier.
  await eventsOf(request, 'us-east-1', {name: 'shop-prod', id: 'e-first00000', application: 'shop'});
  await eventsOf(request, 'us-east-1', {name: 'shop-prod', id: 'e-second0000', application: 'other'});
  assert.deepEqual(asked.map(form => form.get('EnvironmentId')), ['e-first00000', 'e-second0000']);
  assert.ok(asked.every(form => !form.has('EnvironmentName') && !form.has('ApplicationName')));
});
