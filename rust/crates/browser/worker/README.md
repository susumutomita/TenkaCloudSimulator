# Simulator worker

Instantiate one `Simulator` per environment inside a trusted dedicated worker.
Only the embedding application selects modules, local asset readers and the
operator credential. Keep the instance and operator credential in that worker.

```js
import { Simulator } from './simulator.mjs';

const simulator = await Simulator.create({
  module,   // simulator WebAssembly.Module or its source bytes
  operator, // secret operator token string
  python: { host, read }, // optional trusted PythonRunner configuration
  log: line => console.info(line),
});
const { status, headers, body } = await simulator.handle(frame, { signal });
```

A request is a Uint8Array containing a method, space, URI, LF, lines of
`name:value` terminated by LF, an empty line and raw body bytes. Include the
loopback Host and the caller's own authentication in the frame. The adapter
never adds credentials. The body and each header pair belong to the caller.
Preserve the order of repeated header values when forwarding them.

The guest and simulator execute in the same worker. A synchronous SDK call
uses the invocation handle to recheck the saved role. During guest execution,
queued messages cannot interrupt the worker. The interpreter checks its own
deadline, including loops that make no SDK calls.

A request aborted before dispatch rejects with AbortError. A pending Python
request cancelled by the caller or its deadline returns the simulator's
cancellation response. The same Rust handle owns every SDK exchange and the
terminal result. `close()` stops the timers, aborts outstanding Python work
and rejects further calls. Await outstanding requests before terminating the
worker. A completed exchange can have already committed a local change.

The SSM-only build does not require a Python host. To run its tests on Node 24,
set `TENKA_SIMULATOR_WASM` to the built SSM-enabled simulator artifact, then run
`node --no-addons --test rust/crates/browser/worker/simulator.test.mjs` from the repository root.
