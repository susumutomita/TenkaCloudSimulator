// Adapted from TenkaCloud 61dacd6e web/run.js and the Simulator WASI host.
// The caller owns the worker and the per-invocation SDK capability.
import { invoke } from './wasi.mjs';
import { loadPython } from './loader.mjs';
const now = () => performance.now();
const abort = () => new DOMException('Python invocation cancelled', 'AbortError');
const timeout = () => new DOMException('Python deadline exceeded', 'TimeoutError');

export class PythonRunner {
  #host;
  #read;
  #assets;
  #busy = false;
  #progress;

  // host is the trusted Rust WASI host Module, or an async function loading it.
  constructor({ host, read, progress }) {
    this.#host = host;
    this.#progress = progress;
    this.#read = read;
  }

  #load() {
    this.#assets ??= Promise.all([
      loadPython(this.#read, this.#progress),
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

  // Input and output are the Rust host's UTF-8 invocation and execution envelopes.
  // The deadline includes queueing and any outstanding local SDK request.
  async run(input, { timeoutMs, signal, exchange, interrupted }) {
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

    const controller = new AbortController();
    const cancel = () => controller.abort(abort());
    const check = () => {
      if (controller.signal.aborted) throw controller.signal.reason;
      if (now() >= deadline) throw timeout();
    };
    signal?.addEventListener('abort', cancel, { once: true });
    let timer;
    let loaded = false;
    try {
      const assets = await Promise.race([this.#load(), new Promise((_, reject) => {
        controller.signal.addEventListener('abort', () => reject(controller.signal.reason), { once: true });
        timer = setTimeout(() => reject(timeout()), Math.ceil(deadline - now()));
      })]);
      loaded = true;
      check();
      if (this.#busy) throw new Error('Python is already running');
      this.#busy = true;
      try {
        return invoke({ ...assets, input: bytes }, {
          check, interrupted,
          answer(ms) { deadline = Math.min(deadline, now() + ms); },
          exchange(request) {
            check();
            let reply;
            try {
              reply = exchange(request, controller.signal, deadline);
            } catch {
              reply = new TextEncoder().encode(
                '{"error":{"code":"CapabilityFailure","message":"Local capability request failed."}}'
              );
            }
            check();
            if (!(reply instanceof Uint8Array) || reply.length > 65536) {
              throw new TypeError('Expected a synchronous bounded SDK reply');
            }
            return reply;
          },
        });
      } finally {
        this.#busy = false;
      }
    } catch (error) {
      if (!loaded || error instanceof DOMException) throw error;
      throw new Error('Python worker failed', { cause: error });
    } finally {
      clearTimeout(timer);
      signal?.removeEventListener('abort', cancel);
      controller.abort();
    }
  }
}
