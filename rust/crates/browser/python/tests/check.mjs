// Adapted from TenkaCloud 61dacd6e tests/browser (Apache-2.0).
// Exercise a single module worker using the Simulator's own frame and SDK.
import { PythonRunner } from '../runner.mjs';

const encode = value => new TextEncoder().encode(JSON.stringify(value));
const decode = bytes => JSON.parse(new TextDecoder().decode(bytes));
const unpack = s => Uint8Array.from(atob(s), c => c.charCodeAt(0));
function equal(actual, expected) {
  if (JSON.stringify(actual) !== JSON.stringify(expected)) {
    throw new Error('unexpected result: ' + JSON.stringify(actual));
  }
}

async function check() {
  const progress = [];
  const times = [];
  const runner = new PythonRunner({
    host: () => WebAssembly.compileStreaming(fetch('../host.wasm')),
    progress: event => progress.push(event.received),
  });
  const fixture = await (await fetch('fixture.json')).json();
  equal(progress, []);
  const start = performance.now();
  await Promise.all([runner.prepare(), runner.prepare()]);
  const prepare = performance.now() - start;
  const asked = [];
  function exchange(bytes, signal) {
    const { service, operation, parameters } = decode(bytes);
    equal([service, operation, signal.aborted], ['ssm', 'GetParameter', false]);
    asked.push(parameters.Name);
    return encode({result: {Parameter: {Value: parameters.Name}}});
  }
  async function call(event, team = 'red') {
    const before = performance.now();
    const input = encode({
      ...fixture, handler: 'guest.handler', environment: {TEAM: team},
      context: {function_name: 'demo'}, capabilities: true, event,
      timeout_ms: event === 'spin' ? 1500 : 10000,
    });
    const result = decode(await runner.run(input, {timeoutMs: 10000, exchange}));
    times.push([event, performance.now() - before]);
    equal(result.stopped, null);
    const value = decode(unpack(result.payload));
    if (result.function_error) return value.errorType;
    if (event !== 'ask') equal(new TextDecoder().decode(unpack(result.logs)), 'hello\n\n');
    return value;
  }
  equal(await call('天下'), ['天下', 'red', 'demo', 1]);
  equal(await call('ask'), ['/a', '/b']);
  equal(asked, ['/a', '/b']);
  equal(await call('read'), 'FileNotFoundError');
  equal(await call('grow'), 'MemoryError');
  const before = performance.now();
  await call('spin').then(() => {throw new Error('missing timeout');}, e => equal(e.name, 'TimeoutError'));
  const stop = performance.now() - before;
  if (stop < 1450 || stop > 5000) throw new Error('deadline missed');
  equal(await call('next', 'blue'), ['next', 'blue', 'demo', 1]);
  equal(progress.length, 3);
  return {prepare, times, stop, progress, asked};
}
check().then(value => postMessage({value}), e => postMessage({error: String(e)}));
