import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import { gunzipSync } from 'node:zlib';
import { loadPython } from './loader.mjs';

const root = new URL('../../../../', import.meta.url);
const original = name => readFile(new URL('internal/workload/python/assets/' + name, root));
const read = name => readFile(new URL('rust/target/browser-python/' + name, root));
const runtime = 'python.wasm.gz';
const library = 'stdlib.zip';
const hash = bytes => createHash('sha256').update(bytes).digest('hex');

test('the pinned CPython module grows only up to 128 MiB, with unchanged source archives', async () => {
  const { artifacts } = JSON.parse(await readFile(new URL('third_party/python.json', root)));
  const assets = { [runtime]: await read(runtime), [library]: await read(library) };
  const names = [];
  const { module, stdlib } = await loadPython(name => {
    names.push(name);
    return assets[name];
  });
  assert.deepEqual(names.sort(), [runtime, library]);
  assert.equal(hash(stdlib), artifacts[library]);
  assert.notEqual(stdlib.buffer, assets[library].buffer);
  for (const name of names) {
    assert.equal(hash(await original(name)), artifacts[name]);
    assert.equal(hash(await read(name)), hash(assets[name]));
  }
  const imports = { wasi_snapshot_preview1: {}, host: {} };
  for (const { module: namespace, name, kind } of WebAssembly.Module.imports(module)) {
    if (namespace === 'host') assert.equal(name, 'check');
    else assert.equal(namespace, 'wasi_snapshot_preview1');
    assert.equal(kind, 'function');
    imports[namespace][name] = () => assert.fail('unexpected WASI call during instantiation');
  }
  assert.equal(typeof imports.host.check, 'function');
  const { exports: { memory } } = await WebAssembly.instantiate(module, imports);
  assert.equal(memory.buffer.byteLength, 160 * 65536);
  assert.equal(memory.grow(2048 - 160), 160);
  assert.throws(() => memory.grow(1), RangeError);
  assert.equal(memory.buffer.byteLength, 128 * 1024 * 1024);
});

test('the original CPython memory and the bounded reference are pinned', async () => {
  const source = gunzipSync(await original(runtime));
  let offset = 8;
  let count = 0;
  const digest = createHash('sha256').update(source.subarray(0, offset));
  while (offset < source.length) {
    const start = offset;
    const id = source[offset++];
    let size = 0;
    for (let shift = 0; ; shift += 7) {
      assert.ok(shift < 35 && offset < source.length);
      const byte = source[offset++];
      size += (byte & 127) * 2 ** shift;
      if (!(byte & 128)) break;
    }
    offset += size;
    assert.ok(offset <= source.length);
    if (id === 5) {
      count++;
      assert.equal(source.subarray(start, offset).toString('hex'), '05040100a001');
      digest.update(Buffer.from('05060101a0018010', 'hex'));
    } else {
      digest.update(source.subarray(start, offset));
    }
  }
  assert.equal(count, 1);
  assert.equal(digest.digest('hex'), '15e4f7a5483928d9af26abde06ef9b921eaaf4e7629c65b95ff9683d645f03e8');
});

test('missing, truncated or altered artifacts fail before compilation', async () => {
  for (const target of [runtime, library]) {
    await assert.rejects(loadPython(name => name === target ? undefined : read(name)), /Invalid Python asset/);
    await assert.rejects(loadPython(async name => {
      const bytes = await read(name);
      return name === target ? bytes.subarray(0, -1) : bytes;
    }), /Invalid Python asset/);
    await assert.rejects(loadPython(async name => {
      const bytes = await read(name);
      if (name === target) bytes[bytes.length - 1] ^= 1;
      return bytes;
    }), /Python integrity check failed/);
  }
});
