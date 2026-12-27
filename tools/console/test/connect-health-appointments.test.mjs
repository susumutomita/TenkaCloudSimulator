import assert from 'node:assert/strict';
import test from 'node:test';
import {healthAppointmentsAdvertised, healthAppointmentsClient} from '../src/connect-health-appointments.mjs';

const root = '/_simulator/v1/connect-health-appointments/us-east-1/domains';
const domain = {domainId:'dom-Ab123', name:'Demo', enabled:false};
const active = {...domain, domainId:'dom-Cd456', enabled:true};
const path = root + '/' + domain.domainId + '/practice';
const empty = {revision:'r1', appointments:[], interactions:[]};
const signal = new AbortController().signal;
const visitor = 'Visitor1';

test('practice requires the complete operator surface and a supported region', async () => {
  const operations = ['ListDomains','StartPractice','GetPractice','RecordInteraction','EndPractice'];
  const caps = overrides => ({services:{'connect-health-appointments':{scope:'operator', console:true, operations, ...overrides}}});
  assert.ok(healthAppointmentsAdvertised(caps()));
  for (const invalid of [caps({scope:'participant'}), caps({console:false}), {...caps(), consoleScope:{}},
    ...operations.map(name => caps({operations:operations.filter(op => op !== name)}))]) {
    assert.ok(!healthAppointmentsAdvertised(invalid));
  }
  await assert.rejects(healthAppointmentsClient(assert.fail, 'eu-west-1').load(null, signal), /Invalid/);
});

test('one explicit fixture, fixed visitor actions with rotating revisions, and confirmed deletion', async () => {
  const calls = [];
  const replies = [Response.json({domains:[domain,active]}), Response.json(empty, {status:201})];
  const client = healthAppointmentsClient(async (url, options) => {
    assert.equal(options.signal, signal);
    assert.deepEqual([options.mode,options.redirect,options.cache], ['same-origin','error','no-store']);
    assert.deepEqual(options.headers, options.body && {'Content-Type':'application/json'});
    calls.push([options.method, url, options.body && JSON.parse(options.body)]);
    return replies.shift();
  }, 'us-east-1');
  const board = await client.load(null, signal);
  assert.deepEqual(board.selected, domain);
  assert.equal(board.data, undefined);
  let data = await board.start(signal);
  assert.deepEqual(calls, [['GET',root,undefined], ['POST',path,{fixture:'TrainingDay'}]]);
  let previousSlot = 'none';
  for (const [action, input, slot, outcome] of [
    ['Lookup','none','none','NotBooked'], ['Book','09:00','09:00','Booked'], ['Lookup','none','09:00','Found'],
    ['Reschedule','10:00','10:00','Rescheduled'], ['RequestInterpreter','none','10:00','NeedsStaff'],
    ['Cancel','none','none','Cancelled'],
  ]) {
    const revision = data.revision;
    const event = {visitor, action, previousSlot, slot, outcome};
    const expected = {revision:'r' + calls.length, appointments:slot === 'none' ? [] : [{visitor, slot}],
      interactions:[event, ...data.interactions]};
    replies.push(Response.json(expected));
    data = await board.record(data, visitor, action, input, signal);
    assert.deepEqual(data, expected);
    assert.deepEqual(calls.at(-1), ['POST',path + '/interactions',{revision, visitor, action, slot:input}]);
    previousSlot = slot;
  }
  replies.push(new Response(null, {status:204}));
  assert.equal(await board.end(data, signal), undefined);
  assert.deepEqual(calls.at(-1), ['POST',path + '/end',{revision:data.revision}]);
});

test('load only the chosen practice, discard conflicts and late replies, retain other domains on error', async () => {
  const list = () => Response.json({domains:[domain,active]});
  const replies = [list(), Response.json(empty), new Response('untrusted', {status:409}), list(),
    new Response('untrusted', {status:404}), Response.json({domains:[]})];
  const calls = [];
  const client = healthAppointmentsClient(async url => { calls.push(url); return replies.shift(); }, 'us-east-1');
  const board = await client.load(active.domainId, signal);
  assert.deepEqual(board.data, empty);
  const practice = root + '/' + active.domainId + '/practice';
  await assert.rejects(board.record(board.data, visitor, 'Lookup', 'none', signal), error =>
    error.status === 409 && !error.message.includes('untrusted'));
  assert.deepEqual(calls, [root, practice, practice + '/interactions']);
  const gone = await client.load(active.domainId, signal);
  assert.equal(gone.error.status, 404);
  assert.deepEqual(gone.domains, [domain,active]);
  assert.deepEqual(await client.load(null, signal), {domains:[]});
  const controller = new AbortController();
  const stale = healthAppointmentsClient(async () => { controller.abort(); return list(); }, 'us-west-2');
  await assert.rejects(stale.load(active.domainId, controller.signal), {name:'AbortError'});
});

test('reject invalid paths, duplicate appointments, free text, occupied slots and inconsistent writes', async () => {
  const replies = [{domains:[{...active, domainId:'dom-x/..'}]}, {domains:[active]}, {...empty,
    appointments:[{visitor,slot:'10:00'},{visitor:'Visitor2',slot:'10:00'}]}, {domains:[domain]}];
  const client = healthAppointmentsClient(async () => Response.json(replies.shift()), 'us-east-1');
  await assert.rejects(client.load(null, signal), /Invalid/);
  assert.ok((await client.load(null, signal)).error);
  const board = await client.load(null, signal);
  const booked = {...empty, appointments:[{visitor,slot:'10:00'}]};
  for (const args of [['Visitor2','Book','10:00'], [visitor,'Book','11:00'], ['unknown','Lookup','none'],
    [visitor,'Lookup','10:00'], [visitor,'Reschedule','12:00'], [visitor,'other','none']]) {
    await assert.rejects(board.record(booked, ...args, signal), /Invalid/);
  }
  const lookup = {visitor, action:'Lookup', slot:'10:00', previousSlot:'10:00', outcome:'Found'};
  replies.push({...booked, interactions:[lookup]}, {...booked, revision:'r2', interactions:[{...lookup, outcome:'NotBooked'}]});
  await assert.rejects(board.record(booked, visitor, 'Lookup', 'none', signal), /Invalid/);
  await assert.rejects(board.record(booked, visitor, 'Lookup', 'none', signal), /Invalid/);
});
