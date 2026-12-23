import assert from 'node:assert/strict';
import test from 'node:test';
import {createLoader, notificationRows, sinkPath, validName} from '../src/chatbot-notifications.mjs';

const item = (overrides = {}) => ({sequence: 2, messageId: 'm1', topicArn: 'arn:aws:sns:us-east-1:000000000000:alerts', subject: 'Alarm', message: 'cpu high', published: 1765600000.5, ...overrides});

test('names follow the ConfigurationName pattern and form the operator path', () => {
  assert.equal(sinkPath('ops-room_1'), '/_simulator/v1/chatbot/sink/chime-webhook/ops-room_1/notifications');
  for (const bad of ['', 'a b', 'a/b', 'é', 'x'.repeat(129), null]) {
    assert.equal(validName(bad), false);
    assert.throws(() => sinkPath(bad), RangeError);
  }
  assert.equal(validName('x'.repeat(128)), true);
});

test('only the documented list shape is shown', () => {
  const page = notificationRows({notifications: [item()], truncated: true});
  assert.equal(page.truncated, true);
  assert.deepEqual(page.rows[0], {id: 'm1', sequence: 2, topic: 'arn:aws:sns:us-east-1:000000000000:alerts', subject: 'Alarm', message: 'cpu high', published: '2025-12-13T04:26:40.500Z'});
  assert.deepEqual(notificationRows({notifications: [], truncated: false}).rows, []);
  for (const bad of [null, [], {notifications: {}}, {notifications: []}, {notifications: [null], truncated: false},
    {notifications: [item({sequence: '2'})], truncated: false}, {notifications: [item({message: 1})], truncated: false}, {notifications: [item({published: '1'})], truncated: false}]) {
    assert.throws(() => notificationRows(bad), TypeError);
  }
});

function deferred() {
  let resolve;
  const promise = new Promise(r => { resolve = r; });
  return {promise, resolve};
}
const reply = (status, body) => ({ok: status >= 200 && status < 300, status, text: async () => typeof body === 'string' ? body : JSON.stringify(body)});

test('a load for an earlier name that resolves last never replaces the current one', async () => {
  const pending = {};
  const signals = {};
  const request = (path, {signal}) => {
    const name = path.split('/')[6];
    signals[name] = signal;
    pending[name] = deferred();
    return pending[name].promise;
  };
  const states = [];
  const loader = createLoader(request, s => states.push(s));
  const first = loader.load('one');
  const second = loader.load('two');
  assert.equal(signals.one.aborted, true);
  pending.two.resolve(reply(200, {notifications: [item({messageId: 'two'})], truncated: false}));
  await second;
  pending.one.resolve(reply(200, {notifications: [item({messageId: 'one'})], truncated: false}));
  await first;
  const last = states.at(-1);
  assert.equal(last.name, 'two');
  assert.equal(last.page.rows[0].id, 'two');
  assert.ok(!states.some(s => s.page?.rows[0]?.id === 'one'));
});

test('errors stay with their own load and a missing configuration is named', async () => {
  const states = [];
  const answers = [reply(404, 'not found'), reply(500, 'Local chat notification storage unavailable.\n'), reply(200, 'not json'), reply(200, {notifications: [], truncated: false})];
  const loader = createLoader(async () => answers.shift(), s => states.push(s));
  await loader.load('a');
  assert.match(states.at(-1).error, /No Amazon Chime webhook configuration/);
  await loader.load('a');
  assert.equal(states.at(-1).error, 'Local chat notification storage unavailable.');
  await loader.load('a');
  assert.ok(states.at(-1).error);
  assert.equal(states.at(-1).page, null);
  await loader.load('a');
  assert.deepEqual(states.at(-1), {name: 'a', busy: false, error: '', page: {rows: [], truncated: false}});
  await loader.load('bad name');
  assert.match(states.at(-1).error, /configuration name/);
});

test('cancel aborts the running load and drops its result', async () => {
  const states = [];
  let signal;
  const gate = deferred();
  const loader = createLoader((_, options) => { signal = options.signal; return gate.promise; }, s => states.push(s));
  const run = loader.load('a');
  loader.cancel();
  assert.equal(signal.aborted, true);
  gate.resolve(reply(200, {notifications: [item()], truncated: false}));
  await run;
  assert.equal(states.at(-1).busy, true);
  assert.ok(!states.some(s => s.page));
});
