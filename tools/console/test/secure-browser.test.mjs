import test from 'node:test';
import assert from 'node:assert/strict';
import {sbAssociate, sbDisassociate, sbError, sbList, sbLoad, sbShort} from '../src/secure-browser.mjs';

const reply = (status, body) => ({ok: status >= 200 && status < 300, status, text: async () => body === undefined ? '' : typeof body === 'string' ? body : JSON.stringify(body)});
const id = '0f1e2d3c-aaaa-bbbb-cccc-111122223333';
const arn = kind => 'arn:aws:workspaces-web:ap-northeast-1:000000000000:' + kind + '/' + id;

test('load reads every page of portals and both settings kinds with the service headers', async () => {
  const sent = [];
  const request = async (path, options) => {
    sent.push({path, options});
    if (path.startsWith('/portals')) return path.includes('nextToken') ? reply(200, {portals: [{portalArn: arn('portal'), userSettingsArn: arn('userSettings'), portalStatus: 'Incomplete'}]})
      : reply(200, {portals: [{portalArn: 'bad'}], nextToken: 't 1'});
    if (path.startsWith('/userSettings')) return reply(200, {userSettings: [{userSettingsArn: arn('userSettings')}]});
    return reply(200, {});
  };
  const data = await sbLoad(request, 'ap-northeast-1');
  assert.deepEqual(data.portals, [{arn: arn('portal'), name: '-', status: 'Incomplete', userSettings: arn('userSettings'), networkSettings: ''}]);
  assert.deepEqual(data.userSettings, [arn('userSettings')]);
  assert.deepEqual(data.networkSettings, []);
  assert.ok(sent.some(s => s.path === '/portals?maxResults=25&nextToken=t%201'));
  assert.deepEqual(sent[0].options.headers, {'X-Simulator-Service': 'workspaces-web', 'X-Simulator-Region': 'ap-northeast-1'});
  assert.equal(sent[0].options.method, 'GET');
});

test('a repeated token, an endless list and bad bodies are refused', async () => {
  await assert.rejects(sbList(async () => reply(200, {portals: [], nextToken: 'same'}), 'us-east-1', '/portals', 'portals'), /too many pages/);
  let n = 0;
  await assert.rejects(sbList(async () => reply(200, {portals: [], nextToken: 't' + n++}), 'us-east-1', '/portals', 'portals'), /too many pages/);
  await assert.rejects(sbList(async () => reply(200, 'not json'), 'us-east-1', '/portals', 'portals'), /unreadable/);
  await assert.rejects(sbList(async () => reply(200, {portals: 'x'}), 'us-east-1', '/portals', 'portals'), /unreadable/);
});

test('associate and disassociate address the portal and pass the settings ARN as a query', async () => {
  const sent = [];
  const request = async (path, options) => {sent.push([options.method, path]); return reply(200, options.method === 'PUT' ? {portalArn: arn('portal')} : undefined);};
  await sbAssociate(request, 'ap-northeast-1', arn('portal'), 'networkSettings', arn('networkSettings'));
  await sbDisassociate(request, 'ap-northeast-1', arn('portal'), 'userSettings');
  assert.deepEqual(sent, [
    ['PUT', '/portals/' + arn('portal') + '/networkSettings?networkSettingsArn=' + encodeURIComponent(arn('networkSettings'))],
    ['DELETE', '/portals/' + arn('portal') + '/userSettings']]);
});

test('wrong portals, kinds and settings are refused before any request', async () => {
  const request = async () => {throw Error('sent');};
  await assert.rejects(sbAssociate(request, 'us-east-1', arn('portal'), 'userSettings', arn('networkSettings')), /Choose settings/);
  await assert.rejects(sbAssociate(request, 'us-east-1', arn('userSettings'), 'userSettings', arn('userSettings')), /Choose a portal/);
  await assert.rejects(sbDisassociate(request, 'us-east-1', arn('portal'), 'browserSettings'), /Unknown settings kind/);
});

test('refusals show the status and the service message', async () => {
  for (const [status, name] of [[409, 'Conflict'], [404, 'Not found'], [403, 'Access denied'], [400, 'Invalid request']]) {
    await assert.rejects(sbDisassociate(async () => reply(status, {message: 'refused here'}), 'us-east-1', arn('portal'), 'userSettings'), new RegExp(name + ' \\(HTTP ' + status + '\\): refused here'));
  }
  assert.equal(sbError(500, null), 'WorkSpaces Secure Browser error (HTTP 500).');
  assert.equal(sbShort(arn('portal')), id);
  assert.equal(sbShort(''), '-');
});
