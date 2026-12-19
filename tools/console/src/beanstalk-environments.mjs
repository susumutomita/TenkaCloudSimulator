// Elastic Beanstalk environments use native Query operations that the generic
// catalog descriptors leave out, so the panel speaks the wire protocol itself.
export const environmentOperations = ['CreateEnvironment', 'DescribeEnvironments', 'UpdateEnvironment', 'TerminateEnvironment', 'DescribeEvents'];
export const PAGE_SIZE = 100;
export const MAX_PAGES = 50;

// Query bodies: scalars as Name=value, lists as Name.member.N.
export function queryForm(action, input) {
  const form = new URLSearchParams({Action: action, Version: '2010-12-01'});
  const walk = (name, value) => {
    if (value === undefined || value === null || value === '') return;
    if (Array.isArray(value)) value.forEach((item, i) => walk(`${name}.member.${i + 1}`, item));
    else if (typeof value === 'object') Object.entries(value).forEach(([key, item]) => walk(`${name}.${key}`, item));
    else form.append(name, String(value));
  };
  Object.entries(input).forEach(([key, value]) => walk(key, value));
  return form.toString();
}

const entities = {'&amp;': '&', '&lt;': '<', '&gt;': '>', '&quot;': '"', '&apos;': "'"};
const unescapeXML = text => text.replace(/&(amp|lt|gt|quot|apos);/g, match => entities[match]);

// A minimal parser for the simulator's own responses: elements and text, no mixed content.
export function parseXML(text) {
  const source = text.replace(/^﻿/, '').replace(/<\?xml[^>]*\?>/, '').trim();
  const root = {name: '', children: [], text: ''};
  const stack = [root];
  const token = /<(\/?)([A-Za-z0-9_.:-]+)([^>]*?)(\/?)>|([^<]+)/g;
  let match;
  while ((match = token.exec(source))) {
    const top = stack[stack.length - 1];
    if (match[5] !== undefined) { top.text += unescapeXML(match[5]); continue; }
    if (match[1]) {
      if (stack.length < 2 || top.name !== match[2]) throw Error('Malformed XML response.');
      stack.pop();
    } else {
      const node = {name: match[2], children: [], text: ''};
      top.children.push(node);
      if (!match[4]) stack.push(node);
    }
  }
  if (stack.length !== 1 || root.children.length !== 1 || root.text.trim()) throw Error('Malformed XML response.');
  return root.children[0];
}

export const child = (node, name) => node?.children.find(item => item.name === name);
export const text = (node, name) => child(node, name)?.text;
export const members = node => node ? node.children.filter(item => item.name === 'member') : [];

export function errorMessage(body, status) {
  try {
    const root = parseXML(body);
    const error = child(root, 'Error');
    return `${text(error, 'Code') || 'Error'}: ${text(error, 'Message') || 'HTTP ' + status}`;
  } catch { return 'HTTP ' + status; }
}

export function environment(node) {
  const get = name => text(node, name);
  return {name: get('EnvironmentName'), id: get('EnvironmentId'), application: get('ApplicationName'), version: get('VersionLabel') || '',
    description: get('Description') || '', status: get('Status'), health: get('Health'), updated: get('DateUpdated'), created: get('DateCreated'),
    arn: get('EnvironmentArn'), stack: get('SolutionStackName') || get('PlatformArn') || ''};
}

export function event(node) {
  return {date: text(node, 'EventDate'), severity: text(node, 'Severity'), message: text(node, 'Message'), version: text(node, 'VersionLabel') || ''};
}

export async function call(request, region, action, input, signal) {
  const response = await request('/', {method: 'POST', signal, redirect: 'error',
    headers: {'Content-Type': 'application/x-www-form-urlencoded; charset=utf-8', 'X-Simulator-Service': 'elasticbeanstalk', 'X-Simulator-Region': region},
    body: queryForm(action, input)});
  const body = await response.text();
  if (!response.ok) throw Error(errorMessage(body, response.status));
  // Every documented success carries an XML body; an empty one is a protocol error, not an empty list.
  if (!body.trim()) throw Error(`${action} returned an empty response.`);
  const result = child(parseXML(body), `${action}Result`);
  if (!result) throw Error(`${action} returned an unexpected response.`);
  return result;
}

// Follow NextToken until the API stops sending one, or MAX_PAGES pages were read.
export async function listAll(request, region, action, input, collection, parse, signal) {
  const items = [];
  let token;
  for (let page = 0; page < MAX_PAGES; page++) {
    const result = await call(request, region, action, {...input, MaxRecords: PAGE_SIZE, NextToken: token}, signal);
    items.push(...members(child(result, collection)).map(parse));
    token = text(result, 'NextToken');
    if (!token) return {items, truncated: false};
  }
  return {items, truncated: true};
}

export const listEnvironments = (request, region, includeDeleted, signal) =>
  listAll(request, region, 'DescribeEnvironments', {IncludeDeleted: includeDeleted ? 'true' : undefined}, 'Environments', environment, signal);
// Events are read by EnvironmentId: names repeat across applications and after a termination.
export const listEvents = (request, region, environmentId, signal) =>
  listAll(request, region, 'DescribeEvents', {EnvironmentId: environmentId}, 'Events', event, signal);
// The events of the selected environment row; the panel calls this with its selection.
export const eventsOf = (request, region, selected, signal) => listEvents(request, region, selected.id, signal);

export const busyStatuses = ['Launching', 'Updating', 'Terminating'];
export const healthType = health => ({Green: 'success', Yellow: 'warning', Red: 'error'}[health] || 'pending');
export const severityType = severity => ({ERROR: 'error', FATAL: 'error', WARN: 'warning'}[severity] || 'info');

// Configuration: templates are listed through DescribeApplications (the only
// official listing of template names) and read with DescribeConfigurationSettings.
export const templateOperations = ['DescribeApplications', 'CreateConfigurationTemplate', 'UpdateConfigurationTemplate', 'DeleteConfigurationTemplate', 'DescribeConfigurationSettings'];

export function settings(node) {
  return {application: text(node, 'ApplicationName'), template: text(node, 'TemplateName') || '', environment: text(node, 'EnvironmentName') || '',
    stack: text(node, 'SolutionStackName') || text(node, 'PlatformArn') || '', description: text(node, 'Description') || '',
    options: members(child(node, 'OptionSettings')).map(item => ({namespace: text(item, 'Namespace'), name: text(item, 'OptionName'), value: text(item, 'Value') ?? ''}))};
}

// Every template of every application in the Region, application by application.
export async function listTemplates(request, region, signal) {
  const result = await call(request, region, 'DescribeApplications', {}, signal);
  return members(child(result, 'Applications')).flatMap(app =>
    members(child(app, 'ConfigurationTemplates')).map(item => ({application: text(app, 'ApplicationName'), template: item.text, key: `${text(app, 'ApplicationName')}/${item.text}`})));
}

// The configuration set of a template ({application, template}) or of an
// environment ({application, name}).
export async function describeSettings(request, region, target, signal) {
  const input = target.template ? {ApplicationName: target.application, TemplateName: target.template} : {ApplicationName: target.application, EnvironmentName: target.name};
  const result = await call(request, region, 'DescribeConfigurationSettings', input, signal);
  const sets = members(child(result, 'ConfigurationSettings'));
  if (sets.length !== 1) throw Error('DescribeConfigurationSettings returned an unexpected response.');
  return settings(sets[0]);
}

// A detail loader for one selected row: a new selection aborts the previous
// load and a response for an earlier selection is never applied.
export function selectionLoader(load) {
  let current = null;
  return {
    select(key, apply, fail) {
      current?.controller.abort();
      apply(null);
      if (!key) { current = null; return; }
      const token = {key, controller: new AbortController()};
      current = token;
      load(key, token.controller.signal)
        .then(value => { if (current === token && !token.controller.signal.aborted) apply(value); })
        .catch(error => { if (current === token && !token.controller.signal.aborted) fail(error); });
    },
    cancel() { current?.controller.abort(); current = null; },
  };
}

// A write may use loaded settings only when they belong to the selected template.
export const sameTemplate = (detail, selected) => Boolean(detail && selected && detail.application === selected.application && detail.template === selected.template);

export const isProperty = option => option.namespace === 'aws:elasticbeanstalk:application:environment';
