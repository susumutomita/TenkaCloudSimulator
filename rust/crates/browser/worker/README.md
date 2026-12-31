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

## Selecting a browser build

From the Rust workspace run `cargo metadata --format-version=1 --locked --offline --no-deps`.
Find `tenka-sim-browser` in `packages`. Its `metadata.tenka.browser` maps selectable
Cargo features to their primary `service` and bundled `requires` service names.
Follow local feature names in the same package's `features` map recursively,
ignoring dependency edges containing `/`. Take the union of the service names.
These are the keys expected in the authenticated capabilities response.
Check individual operations and limitations there before starting an exercise.

Choose the smallest profile covering all requested services, rejecting unsupported
sets. For example, `aws-ssm` covers SSM alone. `aws-lambda` adds IAM, Lambda and
Logs and enables `aws-ssm` automatically. Build the chosen feature with
`cargo build --locked --release --target wasm32-unknown-unknown -p tenka-sim-browser --features aws-lambda`.

For a local stack, select `aws-cloudformation`. It adds API Gateway and CloudFormation
to `aws-lambda`. The worker accepts the following types in an inline template.

- `AWS::IAM::Role`
- `AWS::Lambda::Function` and `AWS::Lambda::Permission`
- `AWS::ApiGateway::RestApi`, `AWS::ApiGateway::Method`, `AWS::ApiGateway::Deployment` and `AWS::ApiGateway::Stage`

Check `services.cloudformation.resourceTypes` before creating a stack. Use the
same instance for CloudFormation Query requests and for requests to
`/_simulator/providers/aws/_execute-api/{region}/{apiId}/{stage}/`.
The response body is data. Keep the download headers and isolate any rendering
from the trusted worker. After preparing the Python assets below, run
`node --no-addons --test crates/browser/worker/stack.test.mjs` from `rust/`
with the combined browser module built in release mode.

When a feature declares `lazyPython`, use its `package`, `feature` and
`crateType` to build the host. The native library stays unchanged.

```sh
cargo rustc --locked --release --target wasm32-unknown-unknown -p tenka-sim-python --features browser-host --lib --crate-type rlib,cdylib
mkdir -p target/browser-python
cargo run --locked -p tenka-sim-python --example prepare_browser > target/browser-python/python.wasm.gz
cp ../internal/workload/python/assets/stdlib.zip target/browser-python/
```

Supply the host Wasm through `python.host` and the prepared assets from
`target/browser-python` through `python.read`. The same worker loads these
on first execution. A dry run or a denied invocation loads neither.
