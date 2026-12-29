import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';

const bytes = await readFile(process.argv[2]);
const { instance } = await WebAssembly.instantiate(bytes);
const { memory, tenka_buffer, tenka_dispatch } = instance.exports;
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
