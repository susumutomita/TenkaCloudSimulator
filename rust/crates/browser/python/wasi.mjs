// The Rust host owns WASI semantics, the virtual filesystem and all stream
// framing. These adapters only copy bytes between independent linear memories
// and synchronously return the result of the local capability.
const encoder = new TextEncoder();

function copy(from, read, to, write, length) {
  // Neither view survives a call that may grow its memory.
  try {
    new Uint8Array(to.buffer, write >>> 0, length >>> 0)
      .set(new Uint8Array(from.buffer, read >>> 0, length >>> 0));
    return 1;
  } catch {
    return 0;
  }
}

export function invoke({ module, stdlib, host, input }, { check, exchange, answer, interrupted }) {
  let memory;
  const { exports: api } = new WebAssembly.Instance(host, {
    tenka: {
      guest_read: (src, dst, n) => copy(memory, src, api.memory, dst, n),
      guest_write: (dst, src, n) => copy(api.memory, src, memory, dst, n),
      answer_ms: answer,
      wall_ms: () => BigInt(Date.now()),
      monotonic_us: () => BigInt(Math.floor(performance.now() * 1000)),
      random_word() {
        try {
          return BigInt(crypto.getRandomValues(new Uint32Array(1))[0]);
        } catch {
          return -1n;
        }
      },
    },
  });
  function reserve(length) {
    const offset = api.python_buffer(length) >>> 0;
    if (!offset) throw new RangeError('Python input exceeds capacity');
    return new Uint8Array(api.memory.buffer, offset, length);
  }
  function output() {
    return new Uint8Array(api.memory.buffer, api.python_ptr() >>> 0, api.python_len() >>> 0).slice();
  }
  function reply(bytes) {
    reserve(bytes.length).set(bytes);
    if (api.python_reply(bytes.length)) throw new Error('Invalid Python capability response');
    return 0;
  }

  const initial = reserve(stdlib.length + input.length);
  initial.set(stdlib);
  initial.set(input, stdlib.length);
  if (api.python_start(stdlib.length, input.length)) throw new Error('Invalid Python invocation');

  // proc_exit and deadline stop execution immediately, even with frames still
  // on the guest stack. Unexpected guest traps use the Rust trap result.
  const stop = Symbol();
  let status = -1;
  let exited = false;
  function exit(code) {
    status = code;
    throw stop;
  }
  const wasi = Object.create(null);
  for (const { module: namespace, name, kind } of WebAssembly.Module.imports(module)) {
    if (namespace === 'host' && name === 'check' && kind === 'function') continue;
    if (namespace !== 'wasi_snapshot_preview1' || kind !== 'function') {
      throw new Error('Unknown CPython import');
    }
    if (name === 'proc_exit') {
      wasi[name] = code => {
        exited = true;
        exit(code);
      };
      continue;
    }
    const label = encoder.encode(name);
    function call(...args) {
      check();
      const bytes = reserve(args.length * 8 + label.length);
      const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.length);
      args.forEach((value, i) => {
        const word = typeof value === 'bigint' ? value : BigInt(value >>> 0);
        view.setBigUint64(i * 8, word, true);
      });
      bytes.set(label, args.length * 8);
      const code = api.python_wasi(label.length, args.length);
      if (code === -4 || code === -3) throw new DOMException('Python deadline exceeded', 'TimeoutError');
      if (code === -2) {
        // WASI poll_oneoff cannot yield the synchronous interpreter stack.
        // Only this worker waits. The request deadline also bounds this wait.
        const until = performance.now() + (api.python_len() >>> 0);
        do { check(); } while (performance.now() < until);
        return 0;
      }
      if (code === -1) {
        const response = exchange(output());
        check();
        return reply(response);
      }
      return code;
    }
    wasi[name] = call;
  }
  const { exports: guest } = new WebAssembly.Instance(module, {
    host: { check }, wasi_snapshot_preview1: wasi,
  });
  memory = guest.memory;
  try {
    check();
    guest._start();
    check();
    status = 0;
  } catch (error) {
    // Finalize the per-invocation host while its bounded log buffers still
    // exist. Preserve the rejection semantics for standalone callers.
    if (error instanceof DOMException && interrupted &&
        (error.name === 'AbortError' || error.name === 'TimeoutError')) {
      const reason = error.name === 'AbortError' ? -3 : -2;
      if (api.python_finish(reason) === 0) interrupted(output());
    }
    if (error !== stop && !(error instanceof WebAssembly.RuntimeError)) throw error;
  }
  const finish = exited ? api.python_exit : api.python_finish;
  if (finish(status)) throw new Error('Python execution failed');
  return output();
}
