// Run with the SSM-only browser Wasm. Python assets must never be requested.
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import assert from 'node:assert/strict';
import { checkProfile } from './profile-check.mjs';
import { Simulator } from './simulator.mjs';

const module = await WebAssembly.compile(await readFile(
  process.env.TENKA_SIMULATOR_WASM ??
  new URL('../../../target/wasm32-unknown-unknown/release/tenka_sim_browser.wasm', import.meta.url)
));
const operator = Buffer.from(crypto.getRandomValues(new Uint8Array(32))).toString('hex');
const admin = { 'x-simulator-token': operator };
const decode = bytes => JSON.parse(new TextDecoder().decode(bytes));

function frame(line, headers = admin, body = '') {
  const fields = Object.entries({ host: '127.0.0.1', ...headers }).map(([key, value]) => key + ':' + value);
  return new TextEncoder().encode([line, ...fields, '', body].join('\n'));
}

function ssm(operation, input, headers = admin) {
  return frame('POST /', {
    ...headers, 'content-type': 'application/x-amz-json-1.1', 'x-amz-target': 'AmazonSSM.' + operation,
  }, JSON.stringify(input));
}

async function start(t) {
  let loads = 0;
  const load = () => { loads++; throw new Error('Unexpected Python load'); };
  const sim = await Simulator.create({ module, operator, python: { host: load, read: load } });
  t.after(() => {
    sim.close();
    assert.equal(loads, 0);
  });
  return sim;
}

test('each instance owns its in-memory state and copied response bytes', async t => {
  const sim = await start(t);
  const other = await start(t);
  const caps = await sim.handle(frame('GET /_simulator/v1/capabilities'));
  assert.equal(caps.status, 200);
  assert.equal(checkProfile('aws-ssm', decode(caps.body).services), undefined);
  const Name = '/worker/test';
  const Value = '東京';
  const put = ssm('PutParameter', { Name, Type: 'String', Value });
  const get = ssm('GetParameter', { Name });
  assert.equal((await sim.handle(ssm('PutParameter', { Name, Type: 'String', Value }, {}))).status, 401);
  assert.equal((await sim.handle(put)).status, 200);
  assert.equal((await other.handle(get)).status, 400);
  const [allowed, denied, removed] = await Promise.all([
    sim.handle(get),
    sim.handle(ssm('GetParameter', { Name }, { ...admin, 'x-simulator-principal': 'other' })),
    sim.handle(ssm('DeleteParameter', { Name })),
  ]);
  assert.equal(allowed.status, 200);
  assert.equal(denied.status, 403);
  assert.equal(removed.status, 200);
  assert.equal((await sim.handle(get)).status, 400);
  assert.equal(decode(allowed.body).Parameter.Value, Value);
  assert.deepEqual(allowed.headers.filter(([k]) => k === 'x-simulator-iam-decision'),
    [['x-simulator-iam-decision', 'allowed']]);
  assert.equal(denied.headers.some(([k,v]) => k === 'x-simulator-iam-decision' && v === 'allowed'), false);
});

test('aborted input, invalid frames and shutdown do not dispatch writes', async t => {
  const sim = await start(t);
  const Name = '/worker/abort';
  const put = ssm('PutParameter', { Name, Type: 'String', Value: 'unused' });
  await assert.rejects(sim.handle(put, { signal: AbortSignal.abort() }), { name: 'AbortError' });
  await assert.rejects(sim.handle('POST /'), TypeError);
  await assert.rejects(sim.handle(new Uint8Array((17 << 20) + 1)), RangeError);
  assert.equal((await sim.handle(new Uint8Array())).status, 400);
  assert.equal((await sim.handle(ssm('GetParameter', { Name }))).status, 400);
  sim.close();
  await assert.rejects(sim.handle(put), /closed/);
});

test('large frames and response headers survive memory growth', async t => {
  const sim = await start(t);
  const health = 'GET /_simulator/health';
  const reply = await sim.handle(frame(health, admin, ' '.repeat(100000)));
  assert.equal(reply.status, 200);
  assert.equal(decode(reply.body).status, 'ok');
  const login = await sim.handle(frame('POST /_simulator/login',
    { 'content-type': 'application/x-www-form-urlencoded' }, 'token=' + operator));
  assert.equal(login.status, 303);
  const cookies = login.headers.filter(([k]) => k === 'set-cookie');
  assert.equal(cookies.length, 1);
  const cookie = cookies[0][1].split(';')[0];
  assert.equal((await sim.handle(frame(health, { cookie }))).status, 200);
  assert.equal(reply.headers.some(([k]) => k === 'set-cookie'), false);
});
