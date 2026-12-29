// CPython/WASI and its source archive are the original third_party/python.json
// artifacts. Importing this module performs no I/O. The embedding runtime owns
// the compiled module and creates a fresh interpreter per invocation.
const runtime = 'python.wasm.gz';
const library = 'stdlib.zip';
const pins = {
  [runtime]: [2853672, '6e637be0e159d1430239aa86573c665bd142af43d571b238e6aa43496df5dd72'],
  [library]: [2611445, 'de337b9c877d29c3f52630f4754e13d1e33a59ae59e12471b57cf1445fcfc40b'],
};

async function readAsset(name) {
  const url = new URL('../../../../internal/workload/python/assets/' + name, import.meta.url);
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
  await verify(source, 'a1dc511e8700b1d6d6d9485553ddad27fd73b1d137c017bcbe67cab2fac80b3b', 'python.wasm');

  // The exact verified binary has a single defined, exported 32-bit memory
  // at this section boundary. Keep the minimum (160 pages), and constrain
  // growth to 2048 64-KiB pages. The section length and limits are unsigned LEB128.
  const offset = 12150;
  const original = [5, 4, 1, 0, 0xa0, 1];
  const limited = [5, 6, 1, 1, 0xa0, 1, 0x80, 0x10];
  if (!original.every((byte, index) => source[offset + index] === byte)) {
    throw new Error('Unexpected Python memory section');
  }
  const input = new Uint8Array(source.length + limited.length - original.length);
  input.set(source.subarray(0, offset));
  input.set(limited, offset);
  input.set(source.subarray(offset + original.length), offset + limited.length);
  // Only the in-memory compiler input receives the limit. Never persist or
  // return the changed bytes, and reject any change to the other sections.
  await verify(input, '15e4f7a5483928d9af26abde06ef9b921eaaf4e7629c65b95ff9683d645f03e8', 'bounded python.wasm');
  return WebAssembly.compile(input);
}

// Optional trusted host reader accepts only the two fixed artifact names and
// returns Uint8Array or Promise<Uint8Array>. No paths come from guest code.
export async function loadPython(read = readAsset) {
  const [compressed, stdlib] = await Promise.all([asset(read, runtime), asset(read, library)]);
  return { module: await compile(compressed), stdlib };
}
