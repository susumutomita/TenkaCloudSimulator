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
