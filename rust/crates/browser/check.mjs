import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';

const bytes = await readFile(process.argv[2]);
// Match the sqlite-wasm-rs host ABI. No files or external database.
const view = () => new DataView(memory.buffer);
const decode = (offset, length) =>
  new TextDecoder().decode(new Uint8Array(memory.buffer, offset, length));
let responseHeaders;
let timeOffset = 0;
let deadline = Infinity;
let timer;
const { instance } = await WebAssembly.instantiate(bytes, {
  tenka: {
    wall_ms: () => BigInt(Date.now() + timeOffset),
    monotonic_us: () => BigInt(Math.floor(performance.now() * 1000)),
    random_word() {
      try {
        return BigInt(crypto.getRandomValues(new Uint32Array(1))[0]);
      } catch {
        return -1n;
      }
    },
    schedule(ms) {
      const due = performance.now() + ms;
      if (due >= deadline) return;
      clearTimeout(timer);
      deadline = due;
      timer = setTimeout(() => {
        deadline = Infinity;
        instance.exports.tenka_poll();
      }, ms);
    },
    log_bytes(ptr, length) {
      console.info(decode(ptr, length));
    },
    response_header(key, keyLen, value, valueLen) {
      responseHeaders.append(decode(key, keyLen), decode(value, valueLen));
    },
  },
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
      view().setBigInt64(ptr, BigInt(Date.now() + timeOffset), true);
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
const { memory, tenka_buffer, tenka_capacity, tenka_start, tenka_dispatch } = instance.exports;
function write(input) {
  const data = new TextEncoder().encode(input);
  assert.ok(data.length <= tenka_capacity());
  new Uint8Array(memory.buffer, tenka_buffer(), data.length).set(data);
  return data.length;
}

function request(line, headers = {}, body = '') {
  responseHeaders = new Headers();
  const fields = Object.entries({ host: '127.0.0.1', ...headers })
    .map(([key, value]) => key + ':' + value);
  const result = tenka_dispatch(write([line, ...fields, '', body].join('\n')));
  return [result >>> 16, decode(tenka_buffer(), result & 0xffff)];
}

const operator = Buffer.from(crypto.getRandomValues(new Uint8Array(32))).toString('hex');
const admin = { 'x-simulator-token': operator };
const health = 'GET /_simulator/health';
const access = 'POST /_simulator/v1/access';
assert.equal(request(health, admin)[0], 503);
assert.equal(tenka_start(write('short')), 400);
assert.equal(tenka_start(write(operator)), 200);
assert.equal(tenka_start(write(operator)), 409);
assert.equal(tenka_dispatch(tenka_capacity() + 1) >>> 16, 414);
assert.equal(request(health)[0], 401);
assert.equal(request(health, { ...admin, host: 'example.org' })[0], 403);
assert.deepEqual(request(health, admin), [200, '{"status":"ok","simulator":true}']);
assert.deepEqual(request('POST /_simulator/health', admin), [405, '']);
assert.equal(request('GET /unknown', admin)[0], 501);
assert.equal(request(access, {}, '{"Principal":"reader"}')[0], 401);
const [status, body] = request(access, admin, '{"Principal":"reader"}');
assert.equal(status, 200);
const participant = JSON.parse(body);
assert.equal(participant.Principal, 'reader');
assert.match(participant.AccessToken, /^[a-f0-9]{64}$/);
const reader = { 'x-simulator-token': participant.AccessToken };
assert.equal(request(health, reader)[0], 200);
assert.equal(request(access, reader, '{"Principal":"other"}')[0], 403);
assert.equal(request('POST /_simulator/login', {
  'content-type': 'application/x-www-form-urlencoded',
}, 'token=' + participant.AccessToken)[0], 303);
assert.equal(responseHeaders.get('location'), '/_simulator/console/');
const cookie = responseHeaders.get('set-cookie').split(';')[0];
assert.equal(request(health, { cookie })[0], 200);
const capabilities = 'GET /_simulator/v1/capabilities';
assert.equal(request(capabilities)[0], 401);
const [bootstrapStatus, bootstrapBody] = request(capabilities, { cookie, 'x-simulator-principal': 'other' });
assert.equal(bootstrapStatus, 200);
assert.equal(responseHeaders.get('x-simulator-authentication'), 'required');
const player = JSON.parse(bootstrapBody);
assert.equal(player.principal, 'reader');
assert.equal(player.identitySelection, false);
assert.equal(player.persistence, 'memory');
const selected = JSON.parse(request(capabilities, { ...admin, 'x-simulator-principal': 'other' })[1]);
assert.equal(selected.identitySelection, true);
assert.equal(selected.principal, 'other');
timeOffset += 15 * 60 * 1000;
assert.equal(request(health, reader)[0], 401);
assert.equal(request(health, { cookie })[0], 401);
assert.equal(request(health, admin)[0], 200);
