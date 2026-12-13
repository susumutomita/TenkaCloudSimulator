import assert from 'node:assert/strict';
import test from 'node:test';
import {arcCall, arcListAll, arcOverrides, arcRequest, arcRows, arcUpdateInput} from '../src/arc-routing.mjs';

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

test('ARNs accept the 1 to 64 letter and digit identifiers the server accepts', () => {
  const base = 'arn:aws:route53-recovery-control::000000000000:controlpanel/';
  const short = base + 'P1/routingcontrol/Z';
  const long = base + 'A'.repeat(64) + '/routingcontrol/' + 'Zz9'.repeat(21) + 'q';
  assert.deepEqual(arcUpdateInput(short, 'On', ''), {RoutingControlArn: short, RoutingControlState: 'On'});
  assert.deepEqual(arcUpdateInput(long, 'Off', ''), {RoutingControlArn: long, RoutingControlState: 'Off'});
  assert.deepEqual(arcOverrides(base + 'P1/safetyrule/Rule7'), [base + 'P1/safetyrule/Rule7']);
  assert.deepEqual(arcRows({RoutingControls: [{RoutingControlArn: short, RoutingControlState: 'Off'}]}).map(r => r.arn), [short]);
  assert.throws(() => arcUpdateInput(base + 'A'.repeat(65) + '/routingcontrol/Z', 'On', ''), /routing control ARN/);
  assert.throws(() => arcUpdateInput(base + 'P1/routingcontrol/' + 'Z'.repeat(65), 'On', ''), /routing control ARN/);
  assert.throws(() => arcUpdateInput(base + 'P-1/routingcontrol/Z', 'On', ''), /routing control ARN/);
  assert.throws(() => arcOverrides(base + 'P1/safetyrule/rule_7'), /Not a safety rule ARN/);
  assert.throws(() => arcOverrides(base + '/safetyrule/R'), /Not a safety rule ARN/);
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

test('every page is read, a repeated token is an error and a long list is reported truncated', async () => {
  const row = n => ({RoutingControlArn: panel + '/routingcontrol/' + String(n).repeat(32).slice(0, 32), RoutingControlName: 'n' + n, RoutingControlState: 'Off'});
  const bodies = [];
  const paged = async (path, options) => {
    const input = JSON.parse(options.body); bodies.push(input);
    const out = input.NextToken ? {RoutingControls: [row(2)]} : {RoutingControls: [row(1)], NextToken: 't1'};
    return {ok: true, status: 200, text: async () => JSON.stringify(out)};
  };
  const all = await arcListAll(paged, 'us-east-1', {});
  assert.deepEqual(all.rows.map(r => r.name), ['n1', 'n2']);
  assert.equal(all.truncated, false);
  assert.equal(bodies[1].NextToken, 't1');
  const loop = async () => ({ok: true, status: 200, text: async () => JSON.stringify({RoutingControls: [row(1)], NextToken: 'same'})});
  await assert.rejects(arcListAll(loop, 'us-east-1', {}), /Repeated page token/);
  let n = 0;
  const endless = async () => ({ok: true, status: 200, text: async () => JSON.stringify({RoutingControls: [row(1)], NextToken: 't' + n++})});
  const cut = await arcListAll(endless, 'us-east-1', {}, undefined, 3);
  assert.equal(cut.truncated, true);
  assert.equal(cut.rows.length, 3);
});

test('the catalog page renders the generic resource view only for a service that has a resource', async () => {
  // route53-recovery-cluster has no catalog resource: before the guard, selecting it rendered the
  // generic view with an undefined resource and the console page crashed.
  const {readFileSync} = await import('node:fs');
  const source = readFileSync(new URL('../src/catalog.jsx', import.meta.url), 'utf8');
  assert.match(source, /service\.model!=='discovery'&&resource&&<>/);
  assert.doesNotMatch(source, /service\.model!=='discovery'&&<>/);
});
