import test from 'node:test';
import assert from 'node:assert/strict';
import {campaignActions, campaignError, campaignNamed, campaignTime, fleetWiseCall, moveCampaign, readCampaign} from '../src/fleetwise-campaigns.mjs';

const reply = (status, body) => ({ok: status >= 200 && status < 300, status, text: async () => body === undefined ? '' : typeof body === 'string' ? body : JSON.stringify(body)});

test('calls use the JSON 1.0 target, the service and the Region', async () => {
  const sent = [];
  await fleetWiseCall(async (path, options) => {sent.push({path, options}); return reply(200, {});}, 'ap-northeast-1', 'GetCampaign', {name: 'c'});
  assert.equal(sent[0].path, '/');
  assert.equal(sent[0].options.method, 'POST');
  assert.deepEqual(sent[0].options.headers, {'Content-Type': 'application/x-amz-json-1.0', 'X-Amz-Target': 'IoTAutobahnControlPlane.GetCampaign',
    'X-Simulator-Service': 'iotfleetwise', 'X-Simulator-Region': 'ap-northeast-1'});
  assert.deepEqual(JSON.parse(sent[0].options.body), {name: 'c'});
});

test('the campaign is read with its signals and times', async () => {
  const result = await readCampaign(async () => reply(200, {name: 'c', arn: 'arn:c', status: 'RUNNING', targetArn: 'arn:f',
    startTime: 0, expiryTime: 1796903017.5, signalsToCollect: [{name: 'Vehicle.Speed'}, {}]}), 'us-east-1', 'c');
  assert.deepEqual(result.facts, {name: 'c', arn: 'arn:c', status: 'RUNNING', target: 'arn:f', start: '1970-01-01T00:00:00.000Z',
    expiry: '2026-12-10T11:43:37.500Z', signals: ['Vehicle.Speed']});
  await assert.rejects(readCampaign(async () => reply(200, {name: 'other', status: 'RUNNING'}), 'us-east-1', 'c'), /unreadable campaign/);
  await assert.rejects(readCampaign(async () => reply(200, 'not json'), 'us-east-1', 'c'), /unreadable response/);
  await assert.rejects(readCampaign(async () => reply(200, [1]), 'us-east-1', 'c'), /unreadable response/);
});

test('only documented moves are offered and sent', async () => {
  assert.deepEqual(campaignActions('WAITING_FOR_APPROVAL'), ['APPROVE']);
  assert.deepEqual(campaignActions('RUNNING'), ['SUSPEND']);
  assert.deepEqual(campaignActions('SUSPENDED'), ['RESUME']);
  assert.deepEqual(campaignActions('CREATING'), []);
  assert.deepEqual(campaignActions(undefined), []);
  let input;
  assert.equal(await moveCampaign(async (path, o) => {input = JSON.parse(o.body); return reply(200, {status: 'RUNNING'});}, 'us-east-1', 'c', 'APPROVE'), 'RUNNING');
  assert.deepEqual(input, {name: 'c', action: 'APPROVE'});
  await assert.rejects(moveCampaign(async () => reply(200, {}), 'us-east-1', 'c', 'UPDATE'), /Unknown campaign action/);
  await assert.rejects(moveCampaign(async () => reply(200, {}), 'us-east-1', 'c', 'RESUME'), /no campaign status/);
});

test('refusals show the service code and message', async () => {
  await assert.rejects(moveCampaign(async () => reply(400, {__type: 'com.amazonaws#AccessDeniedException', message: 'not allowed'}), 'us-east-1', 'c', 'SUSPEND'),
    /^Error: AccessDeniedException \(HTTP 400\): not allowed$/);
  await assert.rejects(fleetWiseCall(async () => reply(404, {__type: 'ResourceNotFoundException'}), 'us-east-1', 'GetCampaign', {}), /ResourceNotFoundException \(HTTP 404\)\./);
  assert.equal(campaignError(500, null), 'IoT FleetWise error (HTTP 500).');
});

test('names and times never throw', () => {
  assert.equal(campaignNamed({name: 'speeding'}), true);
  for (const bad of [null, {}, {name: ''}, {name: 'bad name'}, {name: 'x'.repeat(101)}]) assert.equal(campaignNamed(bad), false);
  for (const bad of [undefined, null, '', '2026-01-01T00:00:00Z', NaN, Infinity, 1e300]) assert.equal(campaignTime(bad), '-');
});
