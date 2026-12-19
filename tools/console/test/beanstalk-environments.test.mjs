import assert from 'node:assert/strict';
import test from 'node:test';
import {call, describeSettings, environment, eventsOf, errorMessage, healthType, isProperty, listEnvironments, listEvents, listTemplates, parseXML, queryForm, sameTemplate, selectionLoader, settings, severityType, MAX_PAGES} from '../src/beanstalk-environments.mjs';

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

const optionXML = (ns, name, value) => `<member><Namespace>${ns}</Namespace><OptionName>${name}</OptionName><Value>${value}</Value></member>`;
const settingsXML = (inner, options) => result('DescribeConfigurationSettings', `<ConfigurationSettings><member>${inner}<OptionSettings>${options}</OptionSettings></member></ConfigurationSettings>`);

test('templates are listed from DescribeApplications, every application and template', async () => {
  let form;
  const request = async (path, options) => {
    form = new URLSearchParams(options.body);
    return reply(result('DescribeApplications', '<Applications><member><ApplicationName>shop</ApplicationName><ConfigurationTemplates><member>base</member><member>copy</member></ConfigurationTemplates></member>'
      + '<member><ApplicationName>empty</ApplicationName></member><member><ApplicationName>blog</ApplicationName><ConfigurationTemplates><member>base</member></ConfigurationTemplates></member></Applications>'));
  };
  const items = await listTemplates(request, 'us-east-1');
  assert.equal(form.get('Action'), 'DescribeApplications');
  assert.deepEqual(items.map(item => item.key), ['shop/base', 'shop/copy', 'blog/base']);
  assert.deepEqual(await listTemplates(async () => reply(result('DescribeApplications', '<Applications/>')), 'us-east-1'), []);
});

test('describeSettings asks for a template or an environment and parses every option', async () => {
  const asked = [];
  const request = async (path, options) => {
    asked.push(new URLSearchParams(options.body));
    return reply(settingsXML('<ApplicationName>shop</ApplicationName><TemplateName>base</TemplateName><SolutionStackName>stack</SolutionStackName>',
      optionXML('aws:autoscaling:asg', 'MaxSize', '4') + optionXML('aws:elasticbeanstalk:application:environment', 'K', 'a &amp; b') + '<member><Namespace>aws:elasticbeanstalk:application:environment</Namespace><OptionName>EMPTY</OptionName></member>'));
  };
  const set = await describeSettings(request, 'us-east-1', {application: 'shop', template: 'base'});
  await describeSettings(request, 'us-east-1', {application: 'shop', name: 'shop-prod'});
  assert.equal(asked[0].get('TemplateName'), 'base');
  assert.equal(asked[0].has('EnvironmentName'), false);
  assert.equal(asked[1].get('EnvironmentName'), 'shop-prod');
  assert.equal(asked[1].has('TemplateName'), false);
  assert.equal(set.stack, 'stack');
  assert.deepEqual(set.options.map(o => o.value), ['4', 'a & b', '']);
  assert.deepEqual(set.options.map(isProperty), [false, true, true]);
  await assert.rejects(describeSettings(async () => reply(result('DescribeConfigurationSettings', '<ConfigurationSettings/>')), 'us-east-1', {application: 'shop', template: 'x'}), /unexpected response/);
  await assert.rejects(describeSettings(async () => reply('', 204), 'us-east-1', {application: 'shop', template: 'x'}), /empty response/);
});

test('the settings form sends option lists as Query members', () => {
  const form = new URLSearchParams(queryForm('UpdateConfigurationTemplate', {ApplicationName: 'shop', TemplateName: 'base',
    OptionSettings: [{Namespace: 'aws:autoscaling:asg', OptionName: 'MaxSize', Value: '6'}], OptionsToRemove: [{Namespace: 'n', OptionName: 'o'}], SourceConfiguration: {TemplateName: 'base'}}));
  assert.equal(form.get('OptionSettings.member.1.OptionName'), 'MaxSize');
  assert.equal(form.get('OptionsToRemove.member.1.Namespace'), 'n');
  assert.equal(form.get('SourceConfiguration.TemplateName'), 'base');
});

// The response of an earlier selection resolves last and must not be shown.
test('selectionLoader shows only the detail of the current selection', async () => {
  const resolvers = {};
  const seen = [];
  const aborted = [];
  const loader = selectionLoader((key, signal) => new Promise(resolve => { resolvers[key] = resolve; signal.addEventListener('abort', () => aborted.push(key)); }));
  const shown = [];
  loader.select('a', value => shown.push(value), e => seen.push(e));
  loader.select('b', value => shown.push(value), e => seen.push(e));
  resolvers.b({template: 'b'});
  await new Promise(resolve => setTimeout(resolve, 0));
  resolvers.a({template: 'a'});
  await new Promise(resolve => setTimeout(resolve, 0));
  assert.deepEqual(shown, [null, null, {template: 'b'}]);
  assert.deepEqual(aborted, ['a']);
  // Clearing the selection clears the detail and drops the pending load.
  loader.select('c', value => shown.push(value), e => seen.push(e));
  loader.select('', value => shown.push(value), e => seen.push(e));
  resolvers.c({template: 'c'});
  await new Promise(resolve => setTimeout(resolve, 0));
  assert.deepEqual(shown.slice(3), [null, null]);
  assert.deepEqual(seen, []);
});

test('selectionLoader reports only the current selection\'s failure', async () => {
  const rejecters = {};
  const loader = selectionLoader(key => new Promise((_, reject) => { rejecters[key] = reject; }));
  const errors = [];
  loader.select('a', () => {}, e => errors.push(e.message));
  loader.select('b', () => {}, e => errors.push(e.message));
  rejecters.a(Error('old'));
  rejecters.b(Error('new'));
  await new Promise(resolve => setTimeout(resolve, 0));
  assert.deepEqual(errors, ['new']);
});

test('a write uses loaded settings only for the template selected now', () => {
  const detail = settings(parseXML(settingsXML('<ApplicationName>shop</ApplicationName><TemplateName>base</TemplateName>', '')).children[0].children[0].children[0]);
  assert.equal(sameTemplate(detail, {application: 'shop', template: 'base'}), true);
  assert.equal(sameTemplate(detail, {application: 'blog', template: 'base'}), false);
  assert.equal(sameTemplate(detail, {application: 'shop', template: 'copy'}), false);
  assert.equal(sameTemplate(null, {application: 'shop', template: 'base'}), false);
  assert.equal(sameTemplate(detail, null), false);
});
