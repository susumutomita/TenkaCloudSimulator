import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';

const bytes = await readFile(process.argv[2]);
// Match the sqlite-wasm-rs host ABI. No files or external database.
const view = () => new DataView(memory.buffer);
const { instance } = await WebAssembly.instantiate(bytes, {
  env: {
    sqlite_wasm_sleep(us) {
      Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, us / 1000);
    },
    sqlite_wasm_random(ptr, length) {
      for (let i = 0; i < length; i += 65536) {
        crypto.getRandomValues(new Uint8Array(memory.buffer, ptr + i, Math.min(65536, length - i)));
      }
      return 0;
    },
    sqlite_wasm_now_ms(ptr) {
      view().setBigInt64(ptr, BigInt(Date.now()), true);
      return 0;
    },
    sqlite_wasm_tz_offset(seconds, ptr) {
      const minutes = new Date(Number(seconds) * 1000).getTimezoneOffset();
      if (!Number.isFinite(minutes)) return 1;
      view().setInt32(ptr, -minutes * 60, true);
      return 0;
    },
  },
});
const { memory, tenka_buffer, tenka_dispatch } = instance.exports;
assert.equal(instance.exports.tenka_start(), 200);
assert.equal(instance.exports.tenka_start(), 409);
function request(line) {
  const data = new TextEncoder().encode(line);
  const offset = tenka_buffer();
  new Uint8Array(memory.buffer, offset, data.length).set(data);
  const result = tenka_dispatch(data.length);
  const body = new Uint8Array(memory.buffer, offset, result & 0xffff);
  return [result >>> 16, new TextDecoder().decode(body)];
}
assert.deepEqual(request('GET /_simulator/health'), [200, '{"status":"ok","simulator":true}']);
assert.deepEqual(request('POST /_simulator/health'), [405, '']);
assert.equal(request('GET /unknown')[0], 501);
