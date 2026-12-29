// Run against the actual Rust WASI host and the pinned CPython assets.
// Node 24 exercises the isolated-worker fallback by default. Repeat with
// --experimental-wasm-jspi to cover browsers that do not expose shared memory.
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import { PythonRunner } from './runner.mjs';

const root = new URL('../../../../', import.meta.url);
const hostPath = process.env.TENKA_PYTHON_HOST ??
  new URL('rust/target/wasm32-unknown-unknown/release/tenka_sim_python.wasm', root);
const host = async () => WebAssembly.compile(await readFile(hostPath));
const assets = [];
const runner = new PythonRunner({
  host,
  read(name) {
    assets.push(name);
    return readFile(new URL('internal/workload/python/assets/' + name, root));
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
    async exchange(body, signal) {
      assert.equal(signal.aborted, false);
      const request = parse(body);
      calls.push(request);
      await new Promise(resolve => setTimeout(resolve, 5));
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
    async exchange() { throw new Error('private host detail'); },
  });
  assert.deepEqual(response, {
    error: { code: 'CapabilityFailure', message: 'Local capability request failed.' },
  });
  await assert.rejects(runner.run(program, {
    timeoutMs: 10000, exchange: () => Buffer.from('invalid json'),
  }), /Python worker failed/);
});

test('the outer watchdog interrupts a guest that stops making WASI calls', async () => {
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

test('a shorter guest deadline aborts an unresolved SDK exchange', async () => {
  const delayed = Promise.withResolvers();
  let pending;
  const begin = performance.now();
  await assert.rejects(runner.run(channel('return 1', 3000), {
    timeoutMs: 20000,
    exchange(body, signal) {
      pending = signal;
      return delayed.promise;
    },
  }), { name: 'TimeoutError' });
  assert.equal(pending?.aborted, true);
  assert.ok(performance.now() - begin < 10000);
  delayed.resolve(json({}));
});

test('cancel a pending exchange and prevent queued or late SDK calls', async () => {
  const controller = new AbortController();
  const signals = [];
  const ready = Promise.withResolvers();
  const delayed = Promise.withResolvers();
  const program = channel('return call("late")');
  function invoke() {
    return runner.run(program, {
      timeoutMs: 10000,
      signal: controller.signal,
      exchange(body, signal) {
        assert.equal(parse(body), 'started');
        signals.push(signal);
        if (signals.length === 2) ready.resolve();
        return delayed.promise;
      },
    });
  }
  const running = [invoke(), invoke()];
  await Promise.race([...running, ready.promise]);
  await assert.rejects(runner.run(program, { timeoutMs: 100, exchange: assert.fail }),
    { name: 'TimeoutError' });
  controller.abort();
  await Promise.all(running.map(p => assert.rejects(p, { name: 'AbortError' })));
  assert.equal(signals.length, 2);
  assert.ok(signals.every(s => s.aborted));
  delayed.resolve(json({}));
  assert.equal(await success(input('def handler(event, context): return 42')), 42);
});

test('a signed guest exit status cannot select a host termination reason', async () => {
  const program = input('def handler(event, context):\n    import os\n    os._exit(-2)');
  const result = parse(await runner.run(program, { timeoutMs: 10000 }));
  assert.equal(result.stopped, 'Exit(-2)');
});
