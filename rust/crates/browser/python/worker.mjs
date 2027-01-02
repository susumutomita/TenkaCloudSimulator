// One module worker per invocation. Only this trusted script receives messages;
// CPython is linked exclusively against the Rust host's WASI Preview 1 adapter.
import { invoke } from './wasi.mjs';

const port = globalThis.postMessage ? globalThis : (await import('node:worker_threads')).parentPort;
function receive() {
  return new Promise(resolve => {
    if (port.addEventListener) {
      port.addEventListener('message', event => resolve(event.data), { once: true });
      port.start?.();
    } else {
      port.once('message', resolve);
    }
  });
}

const jspi = typeof WebAssembly.Suspending === 'function' && typeof WebAssembly.promising === 'function';
const send = message => port.postMessage(message);

function exchange(body) {
  if (jspi) {
    send({ kind: 'call', body });
    return receive().then(reply => {
      if (reply.kind !== 'reply') throw new Error('Invalid Python channel reply');
      return reply.body;
    });
  }
  // The Node replay harness and isolated browsers can wait in this worker
  // without blocking the simulator worker. No guest memory is shared.
  const mailbox = new SharedArrayBuffer(4 + 65536);
  const cell = new Int32Array(mailbox, 0, 1);
  send({ kind: 'call', body, mailbox });
  Atomics.wait(cell, 0, 0);
  return new Uint8Array(mailbox, 4, Atomics.load(cell, 0) - 1);
}

function sleep(ms) {
  if (jspi) return new Promise(resolve => setTimeout(() => resolve(0), ms));
  Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, ms);
  return 0;
}

function answer(ms) {
  send({ kind: 'answer', deadline: performance.timeOrigin + performance.now() + ms });
}

try {
  if (!jspi && typeof SharedArrayBuffer !== 'function') {
    send({ kind: 'unsupported' });
  } else {
    const body = await invoke(await receive(), { jspi, exchange, sleep, answer });
    send({ kind: 'result', body });
  }
} catch {
  // Never relay guest messages, paths or worker exceptions as host diagnostics.
  send({ kind: 'failed' });
}
