import assert from 'node:assert/strict';
import test from 'node:test';
import {
  CLOUDTRAIL_LOOKUP_KEYS, cloudTrailEventHistory, cloudTrailEventRows, cloudTrailEventsClient,
  cloudTrailLoggingState, cloudTrailLookupInput, cloudTrailRecordText, cloudTrailStatusRow,
} from '../src/cloudtrail-events.mjs';

const target = 'com.amazonaws.cloudtrail.v20131101.CloudTrail_20131101.';
const second = Date.UTC(2026, 10, 6, 12, 0, 0) / 1000;
const wire = (id, patch = {}, record = {}) => ({EventId:id, EventName:'ListTrails', EventSource:'cloudtrail.amazonaws.com', EventTime:second,
  ReadOnly:'true', Username:'simulator-admin', Resources:[], CloudTrailEvent:JSON.stringify({eventID:id, ...record}), ...patch});
const deferred = () => { let resolve, reject; const promise = new Promise((ok, no) => { resolve = ok; reject = no; }); return {promise, resolve, reject}; };
const reply = (body, status = 200) => new Response(body === undefined ? null : typeof body === 'string' ? body : JSON.stringify(body), {status});

test('lookup input carries one supported attribute and the page token', () => {
  assert.deepEqual(cloudTrailLookupInput({key:'', value:''}), {});
  assert.deepEqual(cloudTrailLookupInput({key:'EventName', value:'CreateTrail'}, 'tok'),
    {LookupAttributes:[{AttributeKey:'EventName', AttributeValue:'CreateTrail'}], NextToken:'tok'});
  assert.throws(() => cloudTrailLookupInput({key:'EventName', value:''}));
  assert.throws(() => cloudTrailLookupInput({key:'ResourceType', value:'AWS::S3::Bucket'}));
  assert.deepEqual(CLOUDTRAIL_LOOKUP_KEYS, ['EventName', 'EventSource', 'ReadOnly', 'Username', 'EventId', 'AccessKeyId']);
});

test('event rows read epoch seconds and the error code of the record, and refuse malformed responses', () => {
  const {events, next} = cloudTrailEventRows({Events:[wire('a'), wire('b', {ReadOnly:'false', Username:undefined}, {errorCode:'AccessDeniedException'})], NextToken:'n'});
  assert.equal(next, 'n');
  assert.deepEqual(events.map(event => [event.id, event.time, event.readOnly, event.errorCode, event.user]),
    [['a', '2026-11-06T12:00:00.000Z', true, '', 'simulator-admin'], ['b', '2026-11-06T12:00:00.000Z', false, 'AccessDeniedException', '']]);
  assert.deepEqual(events[0].resources, []);
  assert.deepEqual(JSON.parse(cloudTrailRecordText(events[1])), {eventID:'b', errorCode:'AccessDeniedException'});
  // The text keeps every stored value, also one that a number of the browser cannot hold.
  const stored = '{"a":{"revision":9007199254740993,"ratio":1.0},"2":[],"1":{ },"list":["x: {\\"y\\", [z]}",true, null]}';
  const text = cloudTrailRecordText({record:stored});
  assert.equal(text, '{\n  "a": {\n    "revision": 9007199254740993,\n    "ratio": 1.0\n  },\n  "2": [],\n  "1": {},\n  "list": [\n    "x: {\\"y\\", [z]}",\n    true,\n    null\n  ]\n}');
  assert.deepEqual(JSON.parse(text), JSON.parse(stored));
  const named = [{ResourceType:'AWS::IAM::User', ResourceName:'deployer'}, {ResourceType:'AWS::IAM::AccessKey', ResourceName:'SIMK0'}];
  assert.deepEqual(cloudTrailEventRows({Events:[wire('a', {Resources:named})]}).events[0].resources, [{type:'AWS::IAM::User', name:'deployer'}, {type:'AWS::IAM::AccessKey', name:'SIMK0'}]);
  assert.deepEqual(cloudTrailEventRows({Events:[]}), {events:[], next:undefined});
  for (const body of [null, [], {}, {Events:{}}, {Events:[], NextToken:''}, {Events:[], NextToken:5}, {Events:[wire('a'), wire('a')]},
    {Events:[wire('a', {EventTime:'2026-11-06T12:00:00Z'})]}, {Events:[wire('a', {EventTime:Infinity})]}, {Events:[wire('a', {ReadOnly:'yes'})]},
    {Events:[wire('a', {CloudTrailEvent:'{'})]}, {Events:[wire('a', {CloudTrailEvent:'[]'})]}, {Events:[wire('a', {EventId:''})]},
    {Events:[wire('a', {Username:5})]}, {Events:[wire('a', {Resources:undefined})]}, {Events:[wire('a', {Resources:[null]})]},
    {Events:[wire('a', {Resources:[{ResourceType:'AWS::S3::Bucket'}]})]}, {Events:[wire('a', {Resources:[{ResourceName:'b'}]})]}, {Events:[wire('a', {}, {errorCode:5})]}, {Events:[null]}]) {
    assert.throws(() => cloudTrailEventRows(body), /Invalid CloudTrail response/, JSON.stringify(body));
  }
});

test('status row reads the logging state and optional epoch times', () => {
  assert.deepEqual(cloudTrailStatusRow({IsLogging:false}), {logging:false, started:'', stopped:''});
  assert.deepEqual(cloudTrailStatusRow({IsLogging:true, StartLoggingTime:second + 0.123, StopLoggingTime:second}),
    {logging:true, started:'2026-11-06T12:00:00.123Z', stopped:'2026-11-06T12:00:00.000Z'});
  for (const body of [null, {}, {IsLogging:'true'}, {IsLogging:true, StartLoggingTime:'x'}, {IsLogging:true, StopLoggingTime:NaN}]) assert.throws(() => cloudTrailStatusRow(body));
});

test('client sends official JSON 1.1 requests and handles an empty success body and service errors', async () => {
  const calls = [];
  const answers = [reply({Events:[wire('a')]}), reply(undefined, 204), reply('', 200), reply({IsLogging:true}),
    reply({__type:'com.amazonaws.cloudtrail#TrailNotFoundException', message:'Unknown trail'}, 400), reply('<html>', 502), reply('{', 200), reply({Message:'denied'}, 403), reply({}, 500)];
  const client = cloudTrailEventsClient({region:'us-east-1', request:async (path, options) => { calls.push({path, ...options, body:JSON.parse(options.body)}); return answers.shift(); }});
  const signal = new AbortController().signal;
  assert.equal((await client.lookup({key:'Username', value:'alice'}, 'tok', signal)).events.length, 1);
  assert.equal(await client.setLogging('arn:trail', true, signal), undefined);
  assert.equal(await client.setLogging('arn:trail', false, signal), undefined);
  assert.deepEqual(await client.status('arn:trail', signal), {logging:true, started:'', stopped:''});
  await assert.rejects(client.status('arn:missing', signal), /^Error: TrailNotFoundException: Unknown trail$/);
  await assert.rejects(client.status('arn:trail', signal), /^Error: HTTP 502$/);
  await assert.rejects(client.status('arn:trail', signal), /Invalid CloudTrail response/);
  await assert.rejects(client.lookup({}, undefined, signal), /^Error: denied$/);
  await assert.rejects(client.lookup({}, undefined, signal), /^Error: HTTP 500$/);
  assert.deepEqual(calls.slice(0, 4).map(call => [call.headers['X-Amz-Target'].slice(target.length), call.body]), [
    ['LookupEvents', {LookupAttributes:[{AttributeKey:'Username', AttributeValue:'alice'}], NextToken:'tok'}],
    ['StartLogging', {Name:'arn:trail'}], ['StopLogging', {Name:'arn:trail'}], ['GetTrailStatus', {Name:'arn:trail'}]]);
  for (const call of calls) {
    assert.equal(call.path, '/');
    assert.equal(call.method, 'POST');
    assert.equal(call.signal, signal);
    assert.equal(call.credentials, 'same-origin');
    assert.deepEqual({...call.headers, 'X-Amz-Target':''}, {'Content-Type':'application/x-amz-json-1.1', 'X-Amz-Target':'', 'X-Simulator-Service':'cloudtrail', 'X-Simulator-Region':'us-east-1'});
  }
});

test('event history keeps the first page tokenless and stores each token at the next page index', async () => {
  const seen = [];
  const pages = {undefined:{events:['p1'], next:'t2'}, t2:{events:['p2'], next:'t3'}, t3:{events:['p3']}};
  const history = cloudTrailEventHistory({lookup:async (filter, token) => { seen.push([filter.key, token]); return pages[token]; }});
  await history.search({key:'EventName', value:'ListTrails'});
  assert.deepEqual([history.state().events, history.state().page, history.hasNext()], [['p1'], 0, true]);
  await history.previous();
  await history.next();
  assert.deepEqual([history.state().events, history.state().page, history.hasNext()], [['p2'], 1, true]);
  await history.next();
  assert.deepEqual([history.state().events, history.state().page, history.hasNext()], [['p3'], 2, false]);
  await history.next();
  await history.previous();
  assert.deepEqual([history.state().events, history.state().page], [['p2'], 1]);
  await history.previous();
  assert.deepEqual([history.state().events, history.state().page, history.state().tokens[0]], [['p1'], 0, undefined]);
  assert.deepEqual(seen, [['EventName', undefined], ['EventName', 't2'], ['EventName', 't3'], ['EventName', 't2'], ['EventName', undefined]]);
  // A new search starts again without a token of the old filter.
  await history.search({key:'', value:''});
  assert.deepEqual(seen.at(-1), ['', undefined]);
  assert.deepEqual(history.state().tokens, [undefined, 't2']);
});

test('event history drops a slower earlier lookup and keeps its own error', async () => {
  const first = deferred(), second = deferred();
  const signals = [];
  const answers = [first.promise, second.promise];
  const changes = [];
  const history = cloudTrailEventHistory({lookup:(filter, token, signal) => { signals.push(signal); return answers.shift(); }}, state => changes.push(state));
  const old = history.search({key:'EventName', value:'Old'});
  const current = history.search({key:'EventName', value:'New'});
  assert.equal(signals[0].aborted, true);
  second.resolve({events:['new'], next:'n'});
  await current;
  first.resolve({events:['old'], next:'o'});
  await old;
  assert.deepEqual([history.state().events, history.state().filter.value, history.state().tokens], [['new'], 'New', [undefined, 'n']]);

  const failing = cloudTrailEventHistory({lookup:async () => { throw new Error('AccessDeniedException: no'); }});
  await failing.search({});
  assert.deepEqual([failing.state().error, failing.state().events, failing.state().busy], ['AccessDeniedException: no', null, false]);
  // While a new lookup or page is loading, the previous rows are not shown.
  const pending = deferred();
  const replies = [Promise.resolve({events:['first'], next:'n'}), pending.promise];
  const clearing = cloudTrailEventHistory({lookup:() => replies.shift()});
  await clearing.search({key:'EventName', value:'A'});
  assert.deepEqual(clearing.state().events, ['first']);
  const paging = clearing.next();
  assert.deepEqual([clearing.state().events, clearing.state().busy], [null, true]);
  pending.resolve({events:['second']});
  await paging;
  assert.deepEqual([clearing.state().events, clearing.state().page], [['second'], 1]);
  // A late failure of an aborted lookup does not replace newer rows.
  const late = deferred(), good = deferred();
  const queue = [late.promise, good.promise];
  const mixed = cloudTrailEventHistory({lookup:() => queue.shift()});
  const a = mixed.search({}), b = mixed.search({});
  good.resolve({events:['rows']});
  await b;
  late.reject(new Error('late'));
  await a;
  assert.deepEqual([mixed.state().events, mixed.state().error], [['rows'], '']);
  mixed.cancel();
});

test('logging state of a new selection aborts the previous load, clears its status and never writes with it', async () => {
  const slow = deferred();
  const calls = [];
  const client = {
    status:(arn, signal) => { calls.push(['status', arn]); return arn === 'arn:a' ? slow.promise.then(value => { calls.push(['resolved', arn, signal.aborted]); return value; }) : Promise.resolve({logging:false, started:'', stopped:''}); },
    setLogging:async (arn, logging) => { calls.push(['set', arn, logging]); },
  };
  const state = cloudTrailLoggingState(client);
  const first = state.select('arn:a');
  // Nothing is loaded yet, so a write is not possible.
  await state.setLogging(true);
  const second = state.select('arn:b');
  assert.deepEqual([state.state().arn, state.state().status], ['arn:b', null]);
  await second;
  slow.resolve({logging:true, started:'x', stopped:''});
  await first;
  // The old selection's response resolved last and is dropped.
  assert.deepEqual(state.state(), {arn:'arn:b', status:{logging:false, started:'', stopped:''}, busy:false, error:''});
  await state.setLogging(true);
  assert.deepEqual(calls, [['status', 'arn:a'], ['status', 'arn:b'], ['resolved', 'arn:a', true], ['set', 'arn:b', true], ['status', 'arn:b']]);
});

test('a failed logging write keeps its own error and clears the status it could not confirm', async () => {
  let fail = false;
  const client = {status:async () => ({logging:false, started:'', stopped:''}), setLogging:async () => { if (fail) throw new Error('AccessDeniedException: no'); }};
  const state = cloudTrailLoggingState(client);
  await state.select('arn:a');
  fail = true;
  await state.setLogging(true);
  assert.deepEqual(state.state(), {arn:'arn:a', status:null, busy:false, error:'AccessDeniedException: no'});
  // Without a displayed status no write is sent.
  let sent = false;
  client.setLogging = async () => { sent = true; };
  await state.setLogging(true);
  assert.equal(sent, false);
  state.clear();
  assert.deepEqual(state.state(), {arn:'', status:null, busy:false, error:''});
});
