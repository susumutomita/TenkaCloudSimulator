# Python inside the Simulator worker

Create one PythonRunner in the Simulator module worker. Pass a trusted host
module loader as `host`. Call `prepare()` on demand to fetch the two pinned
assets beside loader.mjs and cache compiled modules. Serve python.wasm.gz as
raw gzip bytes without a Content-Encoding header. No page isolation is needed.

Each `run(input, {timeoutMs, signal, exchange})` creates fresh interpreter and
host instances. The synchronous exchange function receives request bytes, an
abort signal and a monotonic deadline. It must check the current invocation's
authority on each request and return up to 65536 bytes before the deadline.
The tests use synthetic replies. The Simulator's role bridge is still pending.

The interpreter has 128 MiB of linear memory. Instrumentation checks time
every 65536 loop iterations, including code with no WASI calls. During a run
the worker handles only synchronous guest calls. Clock waits occupy the worker.
Queued cancellation messages cannot interrupt synchronous code. Keep callback
work bounded because it cannot be preempted by a JavaScript timer.

## Local verification

From rust/ with the pinned toolchain, Node and optionally Playwright with
Chromium installed, run the following commands.

```sh
cargo rustc --locked --release --target wasm32-unknown-unknown -p tenka-sim-python --features browser-host --lib --crate-type rlib,cdylib
cargo test --locked -p tenka-sim-python --example prepare_browser
mkdir -p target/browser-python
cargo run --locked -p tenka-sim-python --example prepare_browser > target/browser-python/python.wasm.gz
cp ../internal/workload/python/assets/stdlib.zip target/browser-python/
node --no-addons --test crates/browser/python/*.test.mjs
python3 -B crates/browser/python/tests/browser.py
```

The preparation example verifies both source archives and the instrumented
module. The loader checks sizes and digests before compilation. The Chromium
test serves an allowlist over loopback and reports elapsed milliseconds.
