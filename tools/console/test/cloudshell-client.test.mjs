import test from 'node:test';
import assert from 'node:assert/strict';
import {createCloudShellClient} from '../src/cloudshell-client.mjs';
import {serviceAvailable, serviceFromHash, servicesForProvider} from '../src/console-navigation.mjs';

// answers: what the simulator says to each call, in order.
function fixture(...answers) {
  const calls = [], sockets = [], states = [], output = [];
  let size = {rows: 24, cols: 80}, wake;
  const client = createCloudShellClient({
    origin: 'http://127.0.0.1:4566', size: () => size, onState: state => states.push(state),
    onClear: () => output.push('clear'), onOutput: (bytes, earlier) => output.push([new TextDecoder().decode(bytes), earlier]),
    request: async (path, {method}) => {
      calls.push(method);
      const answer = answers.shift();
      return typeof answer === 'string' ? Response.json({Status: answer, Region: 'us-east-1', SignedIn: true}) : new Response(answer[1], {status: answer[0]});
    },
    socket: url => {
      const ws = {url, sent: [], send: text => ws.sent.push(JSON.parse(text)), close: () => { ws.closed = true; }};
      ws.say = message => ws.onmessage({data: JSON.stringify(message)});
      sockets.push(ws);
      return ws;
    },
    pause: () => new Promise(resolve => { wake = resolve; }),
  });
  return {client, calls, sockets, states, output, answers, phases: () => states.map(state => state.phase), resize: next => { size = next; },
    settle: () => new Promise(resolve => setTimeout(resolve)), next: async () => { wake(); await new Promise(resolve => setTimeout(resolve)); }};
}

test('a start waits for the machine and shows its shell', async () => {
  const f = fixture('CREATING', 'CREATING', 'RUNNING'), opened = f.client.open();
  await f.settle(); await f.next(); await f.next(); await opened;
  assert.deepEqual(f.calls, ['POST', 'GET', 'GET']);
  const [ws] = f.sockets;
  assert.equal(ws.url, 'ws://127.0.0.1:4566/_simulator/v1/cloudshell/channel');
  ws.onopen();
  f.client.input('too early');
  f.resize({rows: 40, cols: 120}); // before the terminal is ready
  ws.say({type: 'output', data: btoa('before ')});
  ws.say({type: 'ready'});
  ws.say({type: 'output', data: btoa('now')});
  f.client.input('ls\r');
  assert.deepEqual(ws.sent, [{type: 'open', rows: 24, cols: 80}, {type: 'resize', rows: 40, cols: 120}, {type: 'input', data: btoa('ls\r')}]);
  assert.deepEqual(f.output, ['clear', ['before ', true], ['now', false]]);
  assert.deepEqual(f.phases(), ['starting', 'connecting', 'open']);
});

test('the machine of another role is waited for, and a start that fails is not repeated', async () => {
  const f = fixture('SUSPENDING', 'SUSPENDED', 'CREATING', 'FAILED'), opened = f.client.open();
  await f.settle(); await f.next(); await f.next(); await opened;
  assert.deepEqual(f.calls, ['POST', 'GET', 'POST', 'GET']);
  assert.equal(f.phases().at(-1), 'stopped');
  assert.equal(f.sockets.length, 0);
});

test('a machine that stops while this page waits is not started again', async () => {
  const f = fixture('CREATING', 'SUSPENDED'), opened = f.client.open();
  await f.settle(); await f.next(); await opened;
  assert.deepEqual(f.calls, ['POST', 'GET']);
  assert.equal(f.phases().at(-1), 'stopped');
  const g = fixture('SUSPENDING', 'SUSPENDED', 'CREATING', 'SUSPENDING', 'SUSPENDED'), again = g.client.open();
  await g.settle(); for (let i = 0; i < 3; i++) await g.next(); await again;
  assert.deepEqual(g.calls, ['POST', 'GET', 'POST', 'GET', 'GET']);
  assert.equal(g.phases().at(-1), 'stopped');
  // The machine of another role takes a while to stop. This page has none yet and goes on asking.
  const h = fixture('SUSPENDING', 'SUSPENDED', 'SUSPENDING', 'SUSPENDED', 'CREATING', 'RUNNING'), waits = h.client.open();
  await h.settle(); for (let i = 0; i < 3; i++) await h.next(); await waits;
  assert.deepEqual(h.calls, ['POST', 'GET', 'POST', 'GET', 'POST', 'GET']);
  assert.equal(h.sockets.length, 1);
});

test('a refusal says why, and the end of the sign-in has its own state', async () => {
  for (const [status, text, phase] of [[403, 'not authorized: cloudshell:CreateEnvironment', 'refused'], [423, 'CloudShell is open with another role', 'refused'], [401, 'token', 'signedout']]) {
    const f = fixture([status, text]);
    await f.client.open();
    assert.deepEqual(f.states.at(-1), {phase, status: null, message: text});
  }
});

test('the end of the connection asks whether the machine still runs', async () => {
  for (const [status, phase] of [['RUNNING', 'closed'], ['SUSPENDED', 'stopped']]) {
    const f = fixture('RUNNING', status);
    await f.client.open();
    const [ws] = f.sockets;
    ws.onopen(); ws.say({type: 'ready'}); ws.onclose(); ws.onerror();
    await f.settle();
    assert.deepEqual(f.calls, ['POST', 'GET']);
    assert.equal(f.phases().at(-1), phase);
    ws.say({type: 'output', data: btoa('late')});
    assert.deepEqual(f.output, ['clear']);
  }
});

test('another page restarted the machine, and a message that is no message ends the connection', async () => {
  const f = fixture('RUNNING', 'CREATING', 'CREATING', 'RUNNING');
  await f.client.open();
  const [ws] = f.sockets;
  ws.onopen(); ws.say({type: 'ready'}); ws.say({type: 'surprise'});
  await f.settle(); await f.next();
  assert.equal(ws.closed, true);
  assert.deepEqual(f.calls, ['POST', 'GET', 'POST', 'GET']);
  assert.equal(f.sockets.length, 2);
});

test('an answer that comes too late changes nothing', async () => {
  for (const answer of [Response.json({Status: 'RUNNING'}), Error('lost')]) {
    let reply;
    const states = [], sockets = [], client = createCloudShellClient({origin: 'http://127.0.0.1:4566', size: () => ({rows: 24, cols: 80}),
      onState: state => states.push(`${state.phase} ${state.status?.Status}`), onClear: () => {}, onOutput: () => {}, socket: url => { sockets.push(url); return {close() {}}; },
      request: (path, {method}) => method === 'POST' ? new Promise((resolve, reject) => { reply = value => value instanceof Error ? reject(value) : resolve(value); }) : Promise.resolve(Response.json({Status: 'SUSPENDED'}))});
    const opened = client.open(), stopped = client.stop();
    client.resize(10, 10); // no terminal is there
    assert.equal(await stopped, true);
    reply(answer);
    await opened;
    const second = client.stop();
    assert.deepEqual([states, sockets], [['starting undefined', 'stopping undefined', 'stopped SUSPENDED', 'stopping SUSPENDED'], []]);
    client.dispose();
    assert.equal(await second, false);
  }
});

test('a restart opens a new machine after the old one is gone, and nothing after the page left', async () => {
  const f = fixture('RUNNING', 'SUSPENDING', 'SUSPENDED');
  await f.client.open();
  const stopped = f.client.stop();
  await f.settle(); await f.next();
  assert.equal(await stopped, true);
  assert.equal(f.sockets[0].closed, true);
  assert.deepEqual(f.calls, ['POST', 'DELETE', 'GET']);
  f.answers.push('CREATING', 'RUNNING');
  const opened = f.client.open();
  await f.settle();
  f.client.dispose();
  const states = f.states.length;
  await f.next(); await opened;
  assert.equal(f.states.length, states);
  assert.deepEqual([f.calls.length, f.sockets.length], [4, 1]);
});

test('only a participant sees CloudShell, beside the target of the sign-in', () => {
  const ec2 = {console: true, operations: ['DescribeInstances', 'DescribeVpcs']};
  const ids = (consoleScope, cloudshell = {console: true}) => servicesForProvider('aws', {consoleScope, services: {ssm: {}, ec2, cloudshell}}).map(item => item.id).sort();
  assert.equal(serviceFromHash('#/cloudshell?region=us-east-1'), 'cloudshell');
  assert.deepEqual(ids({cloudShell: true, region: 'us-east-1'}), ['cloudshell']);
  assert.deepEqual(ids({instanceId: 'i-12345678', region: 'us-east-1'}), ['cloudshell', 'ec2', 'ssm-session']);
  assert.deepEqual(ids({cloudShell: true, region: 'us-east-1'}, null), []);
  assert.equal(serviceAvailable('cloudshell', {services: {cloudshell: {console: true}}}), false);
});
