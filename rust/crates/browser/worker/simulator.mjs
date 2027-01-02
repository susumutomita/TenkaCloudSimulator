// Owned by a dedicated worker. Never expose the simulator memory, operator
// token or current role to the isolated Python guest.

const utf8 = new TextDecoder();
const bytes = new TextEncoder();
const abort = () => new DOMException('Request cancelled', 'AbortError');

function platform(schedule, header, log) {
  let memory;
  const view = () => new DataView(memory.buffer);
  const span = (ptr, len) => new Uint8Array(memory.buffer, ptr >>> 0, len >>> 0);
  const read = (ptr, len) => utf8.decode(span(ptr, len));
  // The zip crate links wasm-bindgen metadata through getrandom on wasm32.
  // Neither metadata inspection nor externref allocation is a runtime service
  // of this byte-buffer ABI. Fail closed on any attempt to use either.
  const unexpectedBinding = () => { throw new Error('Unexpected wasm-bindgen runtime call'); };
  return {
    bind(value) { memory = value; },
    imports: {
      __wbindgen_placeholder__: { __wbindgen_describe: unexpectedBinding },
      __wbindgen_externref_xform__: {
        __wbindgen_externref_statics_end: unexpectedBinding,
        __wbindgen_externref_table_set_null: unexpectedBinding,
        __wbindgen_externref_table_grow: unexpectedBinding,
      },
      tenka: {
        wall_ms: () => BigInt(Date.now()),
        monotonic_us: () => BigInt(Math.floor(performance.now() * 1000)),
        random_word() {
          try {
            return BigInt(crypto.getRandomValues(new Uint32Array(1))[0]);
          } catch {
            return -1n;
          }
        },
        schedule,
        log_bytes(ptr, len) {
          const line = read(ptr, len);
          // A caller-supplied logger must not call back into a borrowed instance.
          queueMicrotask(() => log(line));
        },
        response_header(key, keyLen, value, valueLen) {
          header([read(key, keyLen), read(value, valueLen)]);
        },
      },
      env: {
        sqlite_wasm_sleep(us) {
          // SQLite's synchronous sleep occurs only in this dedicated worker.
          const until = performance.now() + us / 1000;
          while (performance.now() < until) { /* no shared memory */ }
        },
        sqlite_wasm_random(ptr, len) {
          const output = span(ptr, len);
          for (let i = 0; i < output.length; i += 65536) {
            crypto.getRandomValues(output.subarray(i, i + 65536));
          }
          return 0;
        },
        sqlite_wasm_now_ms(ptr) {
          view().setBigInt64(ptr >>> 0, BigInt(Date.now()), true);
          return 0;
        },
        sqlite_wasm_tz_offset(seconds, ptr) {
          const minutes = new Date(Number(seconds) * 1000).getTimezoneOffset();
          if (!Number.isFinite(minutes)) return 1;
          view().setInt32(ptr >>> 0, -minutes * 60, true);
          return 0;
        },
      },
    },
  };
}

export class Simulator {
  #api;
  #options;
  #runner;
  #active = new Set();
  #timer;
  #due = Infinity;
  #closed = false;
  #headers;

  // Only the trusted embedding worker selects the module and Python assets.
  static async create({ module, operator, python, log = line => console.info(line) }) {
    if (typeof operator !== 'string') throw new TypeError('Expected operator token');
    const sim = new Simulator();
    const host = platform(ms => sim.#schedule(ms), pair => sim.#headers.push(pair), log);
    const compiled = module instanceof WebAssembly.Module ? module : await WebAssembly.compile(module);
    const { exports: api } = await WebAssembly.instantiate(compiled, host.imports);
    host.bind(api.memory);
    sim.#api = api;
    sim.#options = python;
    const token = bytes.encode(operator);
    try {
      if (token.length > api.tenka_capacity()) throw new RangeError('Operator token too long');
      const ptr = api.tenka_buffer();
      new Uint8Array(api.memory.buffer, ptr, token.length).set(token);
      if (api.tenka_start(token.length) !== 200) throw new Error('Simulator startup failed');
      return sim;
    } catch (error) {
      sim.close();
      throw error;
    } finally {
      token.fill(0);
    }
  }

  #schedule(ms) {
    const delay = Math.min(ms >>> 0, 0x7fffffff);
    const due = performance.now() + delay;
    if (this.#closed || due >= this.#due) return;
    clearTimeout(this.#timer);
    this.#due = due;
    this.#timer = setTimeout(() => {
      this.#due = Infinity;
      if (!this.#closed) this.#api.tenka_poll();
    }, delay);
  }

  // All mutations of the shared frame take place synchronously. Copy each
  // output before awaiting anything or letting another request use the frame.
  #call(invoke, input) {
    if (this.#headers) throw new Error('Reentrant simulator call');
    const api = this.#api;
    const headers = [];
    this.#headers = headers;
    try {
      if (input !== undefined) {
        const ptr = api.tenka_reserve(input.length) >>> 0;
        if (!ptr && input.length) throw new RangeError('Frame exceeds simulator capacity');
        if (ptr) new Uint8Array(api.memory.buffer, ptr, input.length).set(input);
      }
      const result = invoke();
      const status = Number(result >> 32n);
      const len = Number(result & 0xffffffffn);
      const offset = api.tenka_reply() >>> 0;
      return { status, headers, body: new Uint8Array(api.memory.buffer, offset, len).slice() };
    } finally {
      this.#headers = undefined;
    }
  }

  async handle(frame, { signal } = {}) {
    if (this.#closed) throw new Error('Simulator closed');
    if (!(frame instanceof Uint8Array)) throw new TypeError('Expected request bytes');
    if (signal?.aborted) throw abort();
    const api = this.#api;
    const reply = this.#call(api.tenka_send, frame);
    if (reply.status !== 0) return reply;

    const id = api.tenka_pending();
    if (!id) throw new Error('Missing Python invocation');
    const timeoutMs = api.tenka_timeout(id);
    const controller = new AbortController();
    // The deadline includes the first module import. Neither module loading
    // nor worker startup happens while Rust is borrowing a request frame.
    const deadline = performance.now() + timeoutMs;
    const cancel = () => controller.abort();
    this.#active.add(controller);
    signal?.addEventListener('abort', cancel, { once: true });
    const timer = setTimeout(cancel, timeoutMs);
    try {
      let output, partial;
      try {
        if (!timeoutMs) cancel();
        if (!this.#runner) {
          const cancelled = new Promise((_, reject) => {
            if (controller.signal.aborted) reject(abort());
            else controller.signal.addEventListener('abort', () => reject(abort()), { once: true });
          });
          const { PythonRunner } = await Promise.race([import('../python/runner.mjs'), cancelled]);
          this.#runner ??= new PythonRunner(this.#options);
        }
        const remaining = Math.ceil(deadline - performance.now());
        if (remaining <= 0) cancel();
        output = await this.#runner.run(reply.body, {
          timeoutMs: Math.max(1, remaining),
          signal: controller.signal,
          interrupted(bytes) { partial = bytes; },
          exchange: (request, active) => {
            if (active.aborted || controller.signal.aborted || performance.now() >= deadline) throw abort();
            const response = this.#call(() => api.tenka_exchange(id), request);
            if (response.status !== 200) throw new Error('Capability request failed');
            return response.body;
          },
        });
      } catch (error) {
        // Only the Rust host can produce a stopped execution envelope.
        // Loading failures have no guest output and use the fallback below.
        if (partial) return this.#call(() => api.tenka_finish(id), partial);
        if (error?.name === 'TimeoutError') cancel();
        output = new Uint8Array();
      }
      if (controller.signal.aborted || performance.now() >= deadline) return this.#call(() => api.tenka_cancel(id));
      return this.#call(() => api.tenka_finish(id), output);
    } finally {
      clearTimeout(timer);
      this.#active.delete(controller);
      signal?.removeEventListener('abort', cancel);
    }
  }

  close() {
    this.#closed = true;
    clearTimeout(this.#timer);
    for (const controller of this.#active) controller.abort();
  }
}
