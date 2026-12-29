# Python invocation worker

Create one `PythonRunner` per simulator. Pass the trusted, compiled
`tenka_sim_python.wasm` module (or an asynchronous loader) as `host`.
The optional `read(name)` returns the pinned bytes of `python.wasm.gz` or
`stdlib.zip`. Importing the runner does not load Python. Call `await runner.prepare()`
when starting a problem that needs functions, or let the first call load it.

`await runner.run(input, { timeoutMs, signal, exchange })` returns the Rust
host's execution envelope. Both envelopes are UTF-8 JSON bytes. The embedding
service validates the deployment, binds the execution role and region, and
sets the timeout allowed by its API. The shorter of `timeoutMs` and the frame's
`timeout_ms` (default 30 seconds) covers loading, queueing,
guest execution and SDK calls. Two invocations can run at once. Each gets
new interpreter and host instances. Only the compiled modules and pinned
archive are reused.

`exchange(request, signal)` receives the SDK JSON as bytes. It returns bytes,
possibly asynchronously. The callback must observe cancellation before
committing any change. Keep credentials in the simulator. The worker receives
neither an operator token nor a database connection. A timeout or cancellation
terminates the worker even when the guest makes no WASI calls. The promise
rejects with `TimeoutError` or `AbortError`. Termination discards unreturned
worker-local logs. A subsequent invocation starts in a new worker.

## Host boundary

The dedicated worker connects two separate Wasm memories. It calls the Rust
host through the following exports.

- `python_buffer(length)` reserves the next input. Zero signals refusal.
- `python_start(stdlib_len, input_len)` consumes the source ZIP followed by the invocation.
- `python_wasi(name_len, argc)` consumes unsigned 64-bit little-endian arguments followed by the ASCII Preview 1 function name. Nonnegative results are WASI errno values. The worker handles `proc_exit` directly.
- A result of −1 requests an SDK call. Read the bytes at `python_ptr()` with length `python_len()`, then pass the reply via `python_buffer` and `python_reply(length)`.
- A result of −2 requests a wait of `python_len()` milliseconds. A result of −3 waits for the outer deadline. A result of −4 signals an expired guest deadline.
- `python_exit(code)` preserves the signed guest exit code. For other stops,
  `python_finish(status)` prepares the result for `python_ptr()` and `python_len()`. Start, reply and finish return zero on success.

The host imports `guest_read`, `guest_write`, `answer_ms`, `wall_ms`,
`monotonic_us` and `random_word` from `tenka`. The guest receives only the
Preview 1 adapter. JSPI suspends the guest for async calls. If JSPI is absent,
an isolated browser or Node can use a bounded shared reply buffer. Only the
disposable worker waits on it. Other environments reject with `NotSupportedError`.

## Integration tests

Run these from `rust/` with Node 24. The default artifact path is
`target/wasm32-unknown-unknown/release/tenka_sim_python.wasm`.
Set `TENKA_PYTHON_HOST` to override it.

```sh
cargo build --locked --release --target wasm32-unknown-unknown -p tenka-sim-python --features browser-host
node --no-addons --test crates/browser/python/runner.test.mjs
node --no-addons --experimental-wasm-jspi --test crates/browser/python/runner.test.mjs
```

The SDK test checks the channel with a local callback. It does not measure
the SSM storage or authorization layer.
