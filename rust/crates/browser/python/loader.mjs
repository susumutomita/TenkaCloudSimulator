// CPython/WASI is prepared at build time from the pinned third_party/python.json
// artifacts. Importing this module performs no I/O. The embedding runtime owns
// the compiled module and creates a fresh interpreter per invocation.
const runtime = 'python.wasm.gz';
const library = 'stdlib.zip';
const pins = {
  [runtime]: [3002050, 'e3ace13fc39e61d9b7ad166a85f0f2a8aed8d10f55e8bf8f7ad892c449a0b125'],
  [library]: [2611445, 'de337b9c877d29c3f52630f4754e13d1e33a59ae59e12471b57cf1445fcfc40b'],
};

async function readAsset(name) {
  const url = new URL('./' + name, import.meta.url);
  const response = await fetch(url, { mode: 'same-origin', redirect: 'error', credentials: 'omit' });
  if (!response.ok || !response.body) throw new Error('Missing Python asset ' + name);
  const bytes = new Uint8Array(pins[name][0]);
  const reader = response.body.getReader();
  let offset = 0;
  try {
    while (true) {
      const { done, value } = await reader.read();
      if (done) break;
      if (offset + value.length > bytes.length) {
        await reader.cancel();
        throw new Error('Oversized Python asset ' + name);
      }
      bytes.set(value, offset);
      offset += value.length;
    }
  } finally {
    reader.releaseLock();
  }
  return bytes.subarray(0, offset);
}

async function verify(bytes, expected, name) {
  const digest = new Uint8Array(await crypto.subtle.digest('SHA-256', bytes));
  const hex = Array.from(digest, byte => byte.toString(16).padStart(2, '0')).join('');
  if (hex !== expected) throw new Error('Python integrity check failed for ' + name);
}

async function asset(read, name) {
  const data = await read(name);
  const [length, expected] = pins[name];
  if (!(data instanceof Uint8Array) || data.byteLength !== length) {
    throw new Error('Invalid Python asset ' + name);
  }
  // A host reader may reuse its buffers. Verify and consume a private snapshot.
  const bytes = new Uint8Array(data);
  await verify(bytes, expected, name);
  return bytes;
}

async function compile(compressed) {
  const stream = new Blob([compressed]).stream().pipeThrough(new DecompressionStream('gzip'));
  const source = new Uint8Array(await new Response(stream).arrayBuffer());
  await verify(source, '0ca92c5cf67a599f997abc34d1f72ea4a96102da5f22fee92ad0179dfb11c0dc', 'instrumented python.wasm');
  return WebAssembly.compile(source);
}

// A single in-flight download is shared by the calls on this runner.
export async function loadPython(read = readAsset, progress) {
  const total = pins[runtime][0] + pins[library][0];
  let received = 0;
  progress?.({ received, total });
  const load = async name => {
    const bytes = await asset(read, name);
    received += bytes.length;
    progress?.({ received, total });
    return bytes;
  };
  const [compressed, stdlib] = await Promise.all([load(runtime), load(library)]);
  return { module: await compile(compressed), stdlib };
}
