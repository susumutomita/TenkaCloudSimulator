// Exercise the complete worker, including the real CPython guest, role and
// in-memory SSM service. No network or provider credentials are used.
import { execFileSync } from 'node:child_process';
import { readFile } from 'node:fs/promises';
import assert from 'node:assert/strict';
import { Worker } from 'node:worker_threads';
import test from 'node:test';
import { checkProfile } from './profile-check.mjs';
import { Simulator } from './simulator.mjs';

const root = new URL('../../../../', import.meta.url);
const wasm = name => new URL('rust/target/wasm32-unknown-unknown/release/' + name + '.wasm', root);
const module = await readFile(process.env.TENKA_SIMULATOR_WASM ?? wasm('tenka_sim_browser'));
const operator = Buffer.from(crypto.getRandomValues(new Uint8Array(32))).toString('hex');
const decode = bytes => new TextDecoder().decode(bytes);
const source = `
import boto3
from botocore.exceptions import ClientError
def handler(event, context):
    if event.get('wait'):
        try:
            boto3.client('ssm').get_parameter(Name='/sample/setting')
        except ClientError:
            pass
        while True: pass
    print("reading setting")
    try:
        return boto3.client('ssm').get_parameter(Name=event['name'])['Parameter']['Value']
    except ClientError as exc:
        return exc.response['Error']['Code']
`;
const ZipFile = execFileSync('python3', ['-I', '-c', `
import io, sys, zipfile
buf = io.BytesIO()
with zipfile.ZipFile(buf, 'w') as z:
    z.writestr('index.py', sys.stdin.buffer.read())
sys.stdout.buffer.write(buf.getvalue())
`], { input: source }).toString('base64');

test('Lambda uses its own execution role and keeps SSM responsive', async t => {
  let onCall;
  // Observe a real SDK exchange before cancelling the running interpreter.
  const previous = globalThis.Worker;
  globalThis.Worker = class extends Worker {
    constructor(...args) {
      super(...args);
      this.on('message', data => {
        if (data.kind === 'call') onCall?.();
      });
    }
  };
  t.after(() => {
    if (previous) globalThis.Worker = previous;
    else delete globalThis.Worker;
  });
  const loads = [];
  let hosts = 0;
  const sim = await Simulator.create({module, operator, python: {
    host: async () => {
      hosts++;
      return WebAssembly.compile(await readFile(process.env.TENKA_PYTHON_HOST ?? wasm('tenka_sim_python')));
    },
    read: name => {
      loads.push(name);
      return readFile(new URL('internal/workload/python/assets/' + name, root));
    },
  }});
  t.after(() => sim.close());
  const call = async (method, path, headers, data, expected, signal) => {
    const fields = Object.entries({
      host: '127.0.0.1', 'x-simulator-token': operator, 'content-type': 'application/json', ...headers,
    }).map(([k,v]) => k + ':' + v);
    const raw = [method + ' ' + path, ...fields, '', JSON.stringify(data)].join('\n');
    const response = await sim.handle(new TextEncoder().encode(raw), {signal});
    assert.equal(response.status, expected, decode(response.body).slice(0,250));
    return response;
  };
  const name = '/sample/setting';
  const ssm = op => ({'x-amz-target': 'AmazonSSM.' + op, 'content-type': 'application/x-amz-json-1.1'});
  await call('POST', '/', ssm('PutParameter'), {Name:name, Type:'String', Value:'東京'}, 200);
  const policy = Effect => call('PUT', '/_simulator/v1/iam/principals/executor/policy', {}, {
    Version: '2012-10-17', Statement: [{Effect, Action:'ssm:GetParameter', Resource:'*'}],
  }, 200);
  await policy('Allow');
  const api = {'x-simulator-service':'lambda', 'x-simulator-region':'us-east-1'};
  const path = '/2015-03-31/functions';
  await call('POST', path, api, {
    FunctionName:'BrowserJob', Role:'arn:aws:iam::000000000000:role/executor',
    Timeout:10, Handler:'index.handler', Runtime:'python3.12', Code:{ZipFile},
  }, 201);
  const invoke = path + '/BrowserJob/invocations';
  await call('POST', invoke, {...api,'x-amz-invocation-type':'DryRun'}, {name}, 204);
  await call('POST', invoke, {...api,'x-simulator-principal':'reader'}, {name}, 403);
  assert.deepEqual(loads, []);
  assert.equal(hosts, 0);
  const first = await call('POST', invoke, {...api,'x-amz-log-type':'Tail'}, {name}, 200);
  assert.equal(JSON.parse(decode(first.body)), '東京');
  const log = new Map(first.headers).get('x-amz-log-result');
  assert.match(Buffer.from(log,'base64').toString(), /reading setting/);
  await policy('Deny');
  const denied = await call('POST', invoke, api, {name}, 200);
  assert.equal(JSON.parse(decode(denied.body)), 'AccessDeniedException');
  const stop = new AbortController();
  const started = new Promise(resolve => { onCall = resolve; });
  const pending = sim.handle(new TextEncoder().encode([
    'POST ' + invoke, 'host:127.0.0.1', 'x-simulator-token:' + operator,
    'x-simulator-service:lambda', '', '{"wait":true}',
  ].join('\n')), { signal:stop.signal });
  await Promise.race([started, pending.then(() => assert.fail('Function stopped before SDK exchange'))]);
  const result = await call('POST', '/', ssm('GetParameter'), {Name:name}, 200);
  assert.equal(JSON.parse(decode(result.body)).Parameter.Value,'東京');
  stop.abort();
  let timer;
  const cancelled = await Promise.race([
    pending,
    new Promise((_, reject) => {
      timer = setTimeout(() => reject(new Error('Cancellation did not interrupt the guest')), 3000);
    }),
  ]).finally(() => clearTimeout(timer));
  assert.equal(cancelled.status, 200);
  assert.equal(new Map(cancelled.headers).get('x-amz-function-error'), 'Unhandled');
  assert.equal(JSON.parse(decode(cancelled.body)).errorType, 'Runtime.SandboxError');
  assert.deepEqual(loads.sort(), ['python.wasm.gz','stdlib.zip']);
  const caps = await call('GET', '/_simulator/v1/capabilities', {}, undefined, 200);
  const { services } = JSON.parse(decode(caps.body));
  const python = checkProfile('aws-lambda', services);
  assert.equal(python.module, 'tenka_sim_python');
  assert.deepEqual(python.assets.toSorted(), loads);
  assert.equal(hosts, 1);
  assert.equal(services.logs.automaticLambdaDelivery, true);
  assert.equal(services.logs.cloudFormation, false);
  assert.equal(services.iam.instanceProfileCloudFormation, false);
  await call('DELETE', path + '/BrowserJob', api, undefined, 204);
});
