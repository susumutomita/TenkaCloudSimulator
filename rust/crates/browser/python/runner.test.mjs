// Run the same synchronous worker path in Node and in a browser.
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import { PythonRunner } from './runner.mjs';

const root = new URL('../../../../', import.meta.url);
const hostPath = process.env.TENKA_PYTHON_HOST ??
  new URL('rust/target/wasm32-unknown-unknown/release/tenka_sim_python.wasm', root);
const host = async () => WebAssembly.compile(await readFile(hostPath));
const runtime = new URL('rust/target/browser-python/', root);
const assets = [];
const runner = new PythonRunner({
  host,
  read(name) {
    assets.push(name);
    return readFile(new URL(name, runtime));
  },
});
const json = value => Buffer.from(JSON.stringify(value));
const parse = bytes => JSON.parse(new TextDecoder().decode(bytes));
const base64 = value => Buffer.from(value).toString('base64');
function input(source, options = {}) {
  return json({
    program: { 'index.py': base64(source) },
    handler: 'index.handler',
    event: { message: '東京' },
    timeout_ms: 10000,
    ...options,
  });
}
async function success(program, options = {}) {
  const result = parse(await runner.run(program, { timeoutMs: 10000, ...options }));
  assert.equal(result.stopped, null);
  assert.equal(result.function_error, false);
  return parse(Buffer.from(result.payload, 'base64'));
}

test('reject invalid limits and early cancellation before loading any assets', async () => {
  const idle = new PythonRunner({ host, read: assert.fail });
  await assert.rejects(idle.run(new Uint8Array(), { timeoutMs: 0 }), RangeError);
  await assert.rejects(idle.run(new Uint8Array(), { timeoutMs: 60001 }), RangeError);
  await assert.rejects(idle.run(new Uint8Array(), {
    timeoutMs: 1000, signal: AbortSignal.abort(),
  }), { name: 'AbortError' });
});

test('cancelling a load stops only that invocation and a failed load can retry', async () => {
  const blocked = Promise.withResolvers();
  let reads = 0;
  const slow = new PythonRunner({
    read() { reads++; return blocked.promise; },
    host: () => blocked.promise,
  });
  const stop = new AbortController();
  const pending = slow.run(input(""), { timeoutMs: 1000, signal: stop.signal });
  const shared = slow.prepare();
  stop.abort();
  await assert.rejects(pending, { name: 'AbortError' });
  const error = new Error('failed load');
  blocked.reject(error);
  await assert.rejects(shared, error);
  assert.equal(reads, 2);
  await assert.rejects(slow.prepare(), error);
  assert.equal(reads, 4);
});

test('load once and start a fresh guest for every invocation', async () => {
  assert.deepEqual(assets, []);
  await Promise.all([runner.prepare(), runner.prepare()]);
  const code = input(`
import time
count = 0
def handler(event, context):
    global count
    count += 1
    time.sleep(0.01)
    return [count, event["message"]]
`);
  const calls = await Promise.all([success(code), success(code)]);
  assert.deepEqual(calls, [[1, '東京'], [1, '東京']]);
  assert.deepEqual(assets.sort(), ['python.wasm.gz', 'stdlib.zip']);
});

test('local SDK requests and replies cross the two memories in order', async () => {
  const modules = {};
  for (const file of ['boto3.py', 'botocore/__init__.py', 'botocore/exceptions.py']) {
    modules[file] = base64(await readFile(new URL('internal/aws/bridge/' + file, root)));
  }
  const program = input(`
import boto3
def handler(event, context):
    client = boto3.client('ssm')
    return [client.get_parameter(Name=key)['Parameter']['Value'] for key in ('first','second')]
`, { modules, capabilities: true });
  const calls = [];
  // Exercise the channel contract only. The provider adapter owns SSM and IAM.
  const output = await success(program, {
    exchange(body, signal) {
      assert.equal(signal.aborted, false);
      const request = parse(body);
      calls.push(request);
      return json({ result: { Parameter: { Value: request.parameters.Name + ' 東京' } } });
    },
  });
  assert.deepEqual(calls, ['first', 'second'].map(Name => ({
    service: 'ssm', operation: 'GetParameter', parameters: { Name },
  })));
  assert.deepEqual(output, ['first 東京', 'second 東京']);
});

const channel = (source, timeout_ms = 10000) => input(`
from _simulator_bridge import call
def handler(event, context):
    call("started")
    ${source}
`, { capabilities: true, timeout_ms });

test('transport errors are bounded capability failures, not guest traps', async () => {
  const program = channel('return call("second")');
  const response = await success(program, {
    exchange() { throw new Error('private host detail'); },
  });
  assert.deepEqual(response, {
    error: { code: 'CapabilityFailure', message: 'Local capability request failed.' },
  });
  await assert.rejects(runner.run(program, {
    timeoutMs: 10000, exchange: () => Buffer.from('invalid json'),
  }), /Python worker failed/);
});

test('the loop deadline interrupts a guest that stops making WASI calls', async () => {
  let started = false;
  const begin = performance.now();
  await assert.rejects(runner.run(channel('while True: pass', 3000), {
    timeoutMs: 20000,
    exchange(body) {
      assert.equal(parse(body), 'started');
      started = true;
      return json({});
    },
  }), { name: 'TimeoutError' });
  assert.equal(started, true);
  assert.ok(performance.now() - begin < 10000);
});

test('a shorter guest deadline stops the synchronous SDK call before the next request', async () => {
  const calls = [];
  const begin = performance.now();
  await assert.rejects(runner.run(channel('return call("late")', 1500), {
    timeoutMs: 20000,
    exchange(body, signal, deadline) {
      calls.push(signal);
      while (performance.now() < deadline) { /* bounded local work */ }
      return json({});
    },
  }), { name: 'TimeoutError' });
  assert.equal(calls.length, 1);
  assert.ok(calls[0].aborted);
  assert.ok(performance.now() - begin < 10000);
});

test('asynchronous SDK replies cannot be consumed or resumed', async () => {
  let signal;
  const delayed = Promise.withResolvers();
  await assert.rejects(runner.run(channel('return 1'), {
    timeoutMs: 10000, exchange(body, active) { signal = active; return delayed.promise; },
  }), /Python worker failed/);
  assert.equal(signal.aborted, true);
  delayed.resolve(json({}));
});

test('cancellation during exchange prevents queued or late calls', async () => {
  const controller = new AbortController();
  const signals = [];
  const program = channel('return call("late")');
  const options = {
    timeoutMs: 10000,
    signal: controller.signal,
    exchange(body, signal) {
      signals.push(signal);
      controller.abort();
      return json({});
    },
  };
  const results = await Promise.allSettled([runner.run(program, options), runner.run(program, options)]);
  assert.deepEqual(results.map(r => r.reason.name), ['AbortError', 'AbortError']);
  assert.equal(signals.length, 1);
  assert.ok(signals[0].aborted);
  assert.equal(await success(input('def handler(event, context): return 42')), 42);
});

test('a signed guest exit status cannot select a host termination reason', async () => {
  const program = input('def handler(event, context):\n    import os\n    os._exit(-2)');
  const result = parse(await runner.run(program, { timeoutMs: 10000 }));
  assert.equal(result.stopped, 'Exit(-2)');
});
