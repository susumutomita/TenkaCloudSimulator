// The simulator owns this runner. No database handle, execution role or operator
// credential crosses into the disposable worker. Its one capability is exchange.
import { loadPython } from './loader.mjs';

const WorkerType = globalThis.Worker ?? (await import('node:worker_threads')).Worker;
const now = () => performance.timeOrigin + performance.now();
const abort = () => new DOMException('Python invocation cancelled', 'AbortError');
const timeout = () => new DOMException('Python deadline exceeded', 'TimeoutError');

export class PythonRunner {
  #host;
  #read;
  #assets;
  #waiting = new Set();
  #active = 0;

  // host is the trusted Rust WASI host Module, or an async function loading it.
  constructor({ host, read }) {
    this.#host = host;
    this.#read = read;
  }

  #load() {
    this.#assets ??= Promise.all([
      loadPython(this.#read),
      Promise.resolve().then(() => typeof this.#host === 'function' ? this.#host() : this.#host),
    ]).then(([assets, host]) => {
      if (!(host instanceof WebAssembly.Module)) throw new TypeError('Expected a WASI host module');
      return { ...assets, host };
    }).catch(error => {
      this.#assets = undefined;
      throw error;
    });
    return this.#assets;
  }

  async prepare() {
    await this.#load();
  }

  #schedule() {
    while (this.#active < 2 && this.#waiting.size) {
      const [start] = this.#waiting;
      this.#waiting.delete(start);
      this.#active++;
      start().finally(() => {
        this.#active--;
        this.#schedule();
      });
    }
  }

  // Input and output are the Rust host's UTF-8 invocation and execution envelopes.
  // The deadline includes queueing and any outstanding local SDK request.
  async run(input, { timeoutMs, signal, exchange }) {
    if (!(input instanceof Uint8Array)) throw new TypeError('Expected Python invocation bytes');
    if (!Number.isInteger(timeoutMs) || timeoutMs < 1 || timeoutMs > 60000) {
      throw new RangeError('Invalid Python invocation timeout');
    }
    if (signal?.aborted) throw abort();
    if (input.byteLength > 4 << 20) throw new RangeError('Python input exceeds capacity');
    const bytes = new Uint8Array(input);
    // Do not re-encode the envelope: guest event numbers retain their original
    // spelling. Enforce the Rust frame's own deadline even during a blocked
    // exchange or a computation with no further WASI calls.
    const frame = JSON.parse(new TextDecoder('utf-8', { fatal: true }).decode(bytes));
    const limit = frame.timeout_ms ?? 30000;
    if (!Number.isInteger(limit) || limit < 1 || limit > 60000) {
      throw new RangeError('Invalid Python frame timeout');
    }
    let deadline = now() + Math.min(timeoutMs, limit);
    return new Promise((resolve, reject) => {
      const controller = new AbortController();
      const active = controller.signal;
      let timer;
      let worker;
      function expired() {
        if (!active.aborted && now() >= deadline) controller.abort(timeout());
        return active.aborted;
      }
      function arm() {
        clearTimeout(timer);
        if (!expired()) timer = setTimeout(arm, Math.max(1, Math.ceil(deadline - now())));
      }
      function fail() {
        if (!expired()) controller.abort(new Error('Python worker failed'));
      }
      async function message(data) {
        if (expired()) return;
        try {
          if (data.kind === 'answer') {
            deadline = Math.min(deadline, data.deadline);
            arm();
          } else if (data.kind === 'result') {
            resolve(data.body);
            controller.abort();
          } else if (data.kind === 'call') {
            let reply;
            try {
              reply = await exchange(data.body, active);
            } catch {
              // Match exchange.rs for transport failures. A malformed reply
              // still fails protocol validation; never forward host errors.
              reply = new TextEncoder().encode(
                '{"error":{"code":"CapabilityFailure","message":"Local capability request failed."}}'
              );
            }
            if (!expired()) respond(worker, data.mailbox, reply);
          } else if (data.kind === 'unsupported') {
            controller.abort(new DOMException('Python requires Wasm JSPI or isolated workers', 'NotSupportedError'));
          } else fail();
        } catch {
          fail();
        }
      }

      const cancel = () => controller.abort(abort());
      const start = () => new Promise(release => {
        active.addEventListener('abort', release, { once: true });
        try {
          if (expired()) return;
          worker = new WorkerType(new URL('./worker.mjs', import.meta.url), { type: 'module' });
          if (worker.addEventListener) {
            worker.addEventListener('message', event => message(event.data));
            worker.addEventListener('error', fail);
            worker.addEventListener('messageerror', fail);
          } else {
            worker.on('message', message);
            worker.on('error', fail);
            worker.on('messageerror', fail);
            worker.on('exit', fail);
          }
          worker.postMessage({ ...assets, input: bytes }, [bytes.buffer]);
        } catch {
          fail();
        }
      });
      active.addEventListener('abort', () => {
        clearTimeout(timer);
        signal?.removeEventListener('abort', cancel);
        this.#waiting.delete(start);
        worker?.terminate();
        // A normal result already settled the promise before cleanup.
        reject(active.reason);
      }, { once: true });
      signal?.addEventListener('abort', cancel, { once: true });
      arm();
      let assets;
      this.#load().then(loaded => {
        assets = loaded;
        if (expired()) return;
        this.#waiting.add(start);
        this.#schedule();
      }, error => controller.abort(error));
    });
  }
}

function respond(worker, mailbox, reply) {
  if (!(reply instanceof Uint8Array) || reply.length > 65536) {
    throw new Error('Invalid Python channel response');
  }
  if (mailbox) {
    const cell = new Int32Array(mailbox, 0, 1);
    new Uint8Array(mailbox, 4).set(reply);
    Atomics.store(cell, 0, reply.length + 1);
    Atomics.notify(cell, 0);
  } else {
    worker.postMessage({ kind: 'reply', body: new Uint8Array(reply) });
  }
}
