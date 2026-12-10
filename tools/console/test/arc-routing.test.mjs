import assert from 'node:assert/strict';
import test from 'node:test';
import {arcCall, arcOverrides, arcRequest, arcRows, arcUpdateInput} from '../src/arc-routing.mjs';

const panel = 'arn:aws:route53-recovery-control::000000000000:controlpanel/' + 'a'.repeat(32);
const control = panel + '/routingcontrol/' + 'b'.repeat(32);
const rule = panel + '/safetyrule/' + 'c'.repeat(32);

test('requests use the ToggleCustomerAPI target and refuse other operations', () => {
  const {path, options} = arcRequest('us-east-1', 'ListRoutingControls', {});
  assert.equal(path, '/');
  assert.equal(options.headers['X-Amz-Target'], 'ToggleCustomerAPI.ListRoutingControls');
  assert.equal(options.headers['Content-Type'], 'application/x-amz-json-1.0');
  assert.throws(() => arcRequest('us-east-1', 'UpdateRoutingControlStates', {}), /Unknown/);
});

test('override text is split, de-duplicated and validated as safety rule ARNs', () => {
  assert.deepEqual(arcOverrides(`${rule}, ${rule}\n`), [rule]);
  assert.deepEqual(arcOverrides('  '), []);
  assert.throws(() => arcOverrides(rule + ',not-an-arn'), /Not a safety rule ARN/);
  assert.throws(() => arcOverrides(control), /Not a safety rule ARN/);
});

test('an update names a routing control, a state and only the overrides given', () => {
  assert.deepEqual(arcUpdateInput(control, 'On', ''), {RoutingControlArn: control, RoutingControlState: 'On'});
  assert.deepEqual(arcUpdateInput(control, 'Off', rule), {RoutingControlArn: control, RoutingControlState: 'Off', SafetyRulesToOverride: [rule]});
  assert.throws(() => arcUpdateInput(panel, 'On', ''), /routing control ARN/);
  assert.throws(() => arcUpdateInput(control, 'on', ''), /On or Off/);
});

test('rows are checked before they are shown', () => {
  assert.deepEqual(arcRows({RoutingControls: [{RoutingControlArn: control, RoutingControlName: 'east', RoutingControlState: 'On', ControlPanelName: 'app'}]}),
    [{arn: control, name: 'east', state: 'On', panel: 'app'}]);
  assert.throws(() => arcRows({}), /Invalid routing control list/);
  assert.throws(() => arcRows({RoutingControls: [{RoutingControlArn: control, RoutingControlState: 'Maybe'}]}), /Invalid routing control entry/);
});

test('a failed call reports the service message, naming the blocking rule', async () => {
  const request = async () => ({ok: false, status: 400, text: async () => JSON.stringify({__type: 'ConflictException', message: 'blocked by ' + rule})});
  await assert.rejects(arcCall(request, 'us-east-1', 'UpdateRoutingControlState', {}), error => error.message.includes(rule));
  const empty = async () => ({ok: false, status: 500, text: async () => ''});
  await assert.rejects(arcCall(empty, 'us-east-1', 'ListRoutingControls', {}), /HTTP 500/);
  const ok = async () => ({ok: true, status: 200, text: async () => ''});
  assert.deepEqual(await arcCall(ok, 'us-east-1', 'ListRoutingControls', {}), {});
});
