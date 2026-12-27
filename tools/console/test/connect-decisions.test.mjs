import assert from 'node:assert/strict';
import test from 'node:test';
import {
  connectDecisionsAdvertised, connectDecisionsClient, insightActions, shortageBoard,
} from '../src/connect-decisions.mjs';

const region = 'us-east-1';
const empty = {instanceId:'11111111-1111-1111-1111-111111111111', instanceName:'', hasDataset:false};
const active = {instanceId:'22222222-2222-2222-2222-222222222222', instanceName:'Warehouse', hasDataset:true};
const root = '/_simulator/v1/connect-decisions/us-east-1/instances';
const path = root + '/' + active.instanceId + '/insights';
const signal = new AbortController().signal;
const item = {sku:'part-1', stock:2, target:9, shortfall:7, status:'NotStarted', revision:'first'};
const accepted = {...item, status:'InProgress', revision:'second'};
const pending = {...item, status:'PendingResolution', revision:'third'};
const completed = {...item, stock:10, shortfall:0, status:'Completed', revision:'fourth'};

test('only advertise the complete local operator console', () => {
  const all = ['ListInstances','ListInsights','UpdateInsight'];
  const caps = (operations = all, scope = 'operator', visible = true) =>
    ({services:{'connect-decisions':{scope, console:visible, operations}}});
  assert.ok(connectDecisionsAdvertised(caps()));
  assert.ok(!connectDecisionsAdvertised(caps(all, 'participant')));
  assert.ok(!connectDecisionsAdvertised(caps(all, 'operator', false)));
  assert.ok(!connectDecisionsAdvertised({...caps(), consoleScope:{}}));
  for (const name of all) assert.ok(!connectDecisionsAdvertised(caps(all.filter(op => op !== name))));
});

test('select the first dataset, record manual transitions with current revisions and read completion from stock', async () => {
  const calls = [];
  const replies = [{instances:[empty, active]}, {insights:[item]}, accepted,
    {instances:[active]}, {insights:[accepted]}, pending, {instances:[active]}, {insights:[completed]}];
  const client = connectDecisionsClient(async (url, options) => {
    assert.equal(options.signal, signal);
    assert.deepEqual([options.cache, options.redirect, options.mode], ['no-store','error','same-origin']);
    assert.deepEqual(options.headers, options.body && {'Content-Type':'application/json'});
    calls.push([options.method, url, options.body && JSON.parse(options.body)]);
    return Response.json(replies.shift());
  }, region);
  const initial = await shortageBoard(client, undefined, signal);
  assert.deepEqual(initial.selected, active);
  assert.deepEqual(insightActions(initial.insights[0].status), ['Accept','ActionTaken']);
  await initial.api.update(initial.insights[0], 'Accept', signal);
  const started = await shortageBoard(client, active.instanceId, signal);
  assert.deepEqual(insightActions(started.insights[0].status), ['ActionTaken']);
  await started.api.update(started.insights[0], 'ActionTaken', signal);
  assert.deepEqual(insightActions(pending.status), []);
  const done = await shortageBoard(client, active.instanceId, signal);
  assert.deepEqual(done.insights, [completed]);
  assert.deepEqual(insightActions(done.insights[0].status), []);
  const reads = [['GET',root,undefined],['GET',path,undefined]];
  assert.deepEqual(calls, [...reads, ['POST',path+'/part-1',{action:'Accept',revision:'first'}],
    ...reads, ['POST',path+'/part-1',{action:'ActionTaken',revision:'second'}], ...reads]);
});

test('no insights call for missing data, and an invalid dataset does not hide other instances', async () => {
  const replies = [Response.json({instances:[]}), Response.json({instances:[active,empty]}),
    Response.json({instances:[active,empty]}), new Response('untrusted detail', {status:409})];
  const client = connectDecisionsClient(async () => replies.shift(), region);
  assert.deepEqual((await shortageBoard(client, undefined, signal)).instances, []);
  const blank = await shortageBoard(client, empty.instanceId, signal);
  assert.deepEqual(blank.selected, empty);
  assert.equal(blank.insights, undefined);
  const bad = await shortageBoard(client, active.instanceId, signal);
  assert.equal(bad.error.status, 409);
  assert.doesNotMatch(bad.error.message, /untrusted detail/);
  assert.deepEqual(bad.instances, [active,empty]);
  assert.equal(bad.insights, undefined);
});

test('reject inconsistent or duplicate data, stale actions and a late response after cancellation', async () => {
  const invalid = /Invalid Connect Decisions/;
  const responses = [
    Response.json({instances:[active,active]}), Response.json({insights:[item,item]}),
    Response.json({insights:[{...item, shortfall:4}]}), Response.json({insights:[{...item, status:'Completed'}]}),
    Response.json({...accepted, revision:item.revision}), Response.json({...accepted, sku:'other'}),
    new Response(null, {status:409}), Response.json(pending),
  ];
  const client = connectDecisionsClient(async () => responses.shift(), region);
  await assert.rejects(client.instances(signal), invalid);
  assert.throws(() => client.instance('../other'), invalid);
  const api = client.instance(active.instanceId);
  for (let i = 0; i < 3; i++) await assert.rejects(api.list(signal), invalid);
  for (const [row, action] of [[item, 'Complete'], [accepted, 'Accept'], [pending,'ActionTaken'],
    [completed,'Accept'], [{...item, sku:'../other'}, 'Accept'], [{...item, revision:''},'Accept']]) {
    await assert.rejects(api.update(row, action, signal), invalid);
  }
  await assert.rejects(api.update(item, 'Accept', signal), invalid);
  await assert.rejects(api.update(item, 'Accept', signal), invalid);
  await assert.rejects(api.update(item, 'Accept', signal), {status:409});
  await api.update(item, 'ActionTaken', signal);
  assert.equal(responses.length, 0);
  const controller = new AbortController();
  const late = connectDecisionsClient(async () => {
    controller.abort();
    return Response.json({instances:[active]});
  }, region);
  await assert.rejects(shortageBoard(late, undefined, controller.signal), {name:'AbortError'});
});
