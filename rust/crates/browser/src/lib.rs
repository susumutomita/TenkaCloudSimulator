//! Single-worker adapter. JS owns the platform and the operator credential.
//! Request frames contain METHOD SP URI, LF-delimited headers, an empty
//! line, and raw body bytes. Each frame is exactly one request, not a stream.
#![cfg(target_arch = "wasm32")]

use http::Request;
use std::{
    cell::RefCell,
    future::poll_fn,
    pin::Pin,
    sync::Arc,
    task::{Context, Poll, Wake, Waker},
    time::Duration,
};
use tenka_simulator::{Host, Simulator, schema};

type Task = Pin<Box<dyn Future<Output = ()>>>;
const CAPACITY: usize = 8192;
thread_local! {
    static BUFFER: RefCell<[u8; CAPACITY]> = const { RefCell::new([0; CAPACITY]) };
    static RESERVED: std::cell::Cell<bool> = const { std::cell::Cell::new(false) };
    static FRAME: RefCell<Vec<u8>> = const { RefCell::new(Vec::new()) };
    static INSTANCE: RefCell<Option<Simulator<Worker>>> = const { RefCell::new(None) };
    static TASKS: RefCell<Vec<Task>> = const { RefCell::new(Vec::new()) };
}

// SAFETY: only the trusted worker supplies these imports. Offsets describe
// read-only bytes copied synchronously. Timers must never reenter the module.
#[allow(unsafe_code, reason = "WebAssembly worker platform imports")]
#[link(wasm_import_module = "tenka")]
unsafe extern "C" {
    safe fn wall_ms() -> i64;
    safe fn monotonic_us() -> u64;
    safe fn random_word() -> i64;
    safe fn schedule(ms: u32);
    safe fn log_bytes(offset: usize, len: usize);
    safe fn response_header(name: usize, name_len: usize, value: usize, value_len: usize);
}

struct Worker;

impl Wake for Worker {
    fn wake(self: Arc<Self>) {
        schedule(0);
    }
}

impl Host for Worker {
    fn unix_millis(&self) -> i64 {
        wall_ms()
    }

    fn elapsed(&self) -> Duration {
        Duration::from_micros(monotonic_us())
    }

    fn random(&self, bytes: &mut [u8]) -> Result<(), String> {
        for part in bytes.chunks_mut(4) {
            let word = u32::try_from(random_word()).map_err(|_| "Web Crypto unavailable")?;
            part.copy_from_slice(&word.to_le_bytes()[..part.len()]);
        }
        Ok(())
    }

    fn log(&self, line: &str) {
        log_bytes(line.as_ptr() as usize, line.len());
    }

    fn sleep(&self, duration: Duration) -> Task {
        let until = self.elapsed().saturating_add(duration);
        Box::pin(poll_fn(move |_| {
            let remaining = until.saturating_sub(Worker.elapsed());
            if remaining.is_zero() {
                return Poll::Ready(());
            }
            schedule(remaining.as_millis().clamp(1, i32::MAX as u128) as u32);
            Poll::Pending
        }))
    }

    fn spawn(&self, task: Task) {
        TASKS.with_borrow_mut(|tasks| tasks.push(task));
        schedule(0);
    }
}

/// Poll outside the borrow so a task can spawn its own children.
#[allow(unsafe_code, reason = "unique Wasm export name")]
#[unsafe(no_mangle)]
pub extern "C" fn tenka_poll() {
    let mut tasks = TASKS.take();
    let waker = Waker::from(Arc::new(Worker));
    let mut cx = Context::from_waker(&waker);
    tasks.retain_mut(|task| task.as_mut().poll(&mut cx).is_pending());
    TASKS.with_borrow_mut(|queue| queue.append(&mut tasks));
}

#[allow(unsafe_code, reason = "unique Wasm export name")]
#[unsafe(no_mangle)]
pub extern "C" fn tenka_buffer() -> *mut u8 {
    BUFFER.with_borrow_mut(|buffer| buffer.as_mut_ptr())
}

#[allow(unsafe_code, reason = "unique Wasm export name")]
#[unsafe(no_mangle)]
pub extern "C" fn tenka_capacity() -> usize {
    CAPACITY
}

/// Start exactly once using the host's operator credential in the buffer.
#[allow(unsafe_code, reason = "unique Wasm export name")]
#[unsafe(no_mangle)]
pub extern "C" fn tenka_start(len: usize) -> u32 {
    INSTANCE.with_borrow_mut(|instance| {
        BUFFER.with_borrow_mut(|buffer| {
            let Some(input) = buffer.get_mut(..len) else {
                return 400;
            };
            let result = if instance.is_some() {
                409
            } else if let Ok(operator) = std::str::from_utf8(input) {
                match schema::memory(&Default::default(), &Worker) {
                    Ok(db) => match Simulator::new(Worker, operator, db) {
                        Ok(sim) => {
                            *instance = Some(sim);
                            200
                        }
                        Err(_) => 400,
                    },
                    Err(_) => 500,
                }
            } else {
                400
            };
            input.fill(0);
            result
        })
    })
}

fn request(frame: &[u8]) -> Option<Request<Vec<u8>>> {
    let end = frame.windows(2).position(|pair| pair == b"\n\n")?;
    let mut lines = std::str::from_utf8(&frame[..end]).ok()?.split('\n');
    let (method, uri) = lines.next()?.split_once(' ')?;
    let mut builder = Request::builder().method(method).uri(uri);
    for line in lines {
        let (name, value) = line.split_once(':')?;
        builder = builder.header(name, value);
    }
    builder.body(frame[end + 2..].to_vec()).ok()
}

fn dispatch(input: &mut [u8], limit: usize) -> (u32, Vec<u8>) {
    let parsed = request(input);
    input.fill(0);
    INSTANCE.with_borrow(|instance| {
        let Some(sim) = instance else {
            return (503, Vec::new());
        };
        let Some(request) = parsed else {
            return (400, Vec::new());
        };
        #[cfg(feature = "aws-lambda")]
        if limit == usize::MAX {
            let (id, response) = sim.begin_worker(request);
            PENDING.set(id);
            if id != 0 {
                return (0, response.into_body());
            }
            return render(response, limit);
        }
        render(sim.handle(request), limit)
    })
}

fn render(response: http::Response<Vec<u8>>, limit: usize) -> (u32, Vec<u8>) {
    if response.body().len() > limit {
        return (500, Vec::new());
    }
    for (key, value) in response.headers() {
        let name = key.as_str();
        let bytes = value.as_bytes();
        response_header(
            name.as_ptr() as usize,
            name.len(),
            bytes.as_ptr() as usize,
            bytes.len(),
        );
    }

    (u32::from(response.status().as_u16()), response.into_body())
}

/// Preserve the original fixed buffer ABI for existing clients.
/// High 16 bits: HTTP status. Low 16 bits: body length.
#[allow(unsafe_code, reason = "unique Wasm export name")]
#[unsafe(no_mangle)]
pub extern "C" fn tenka_dispatch(len: usize) -> u32 {
    BUFFER.with_borrow_mut(|buffer| {
        let Some(input) = buffer.get_mut(..len) else {
            return 414 << 16;
        };
        let (status, body) = dispatch(input, CAPACITY);
        buffer[..body.len()].copy_from_slice(&body);
        (status << 16) | body.len() as u32
    })
}

/// Trusted Worker ABI for larger requests. Reserve once per request. Size
/// includes up to 16 MiB of object data and 1 MiB for headers and framing.
/// Read memory.buffer again after every call that can grow Wasm memory.
#[allow(unsafe_code, reason = "unique Wasm export name")]
#[unsafe(no_mangle)]
pub extern "C" fn tenka_reserve(len: usize) -> *mut u8 {
    FRAME.with_borrow_mut(|frame| {
        RESERVED.set(false);
        frame.fill(0);
        frame.clear();
        if len == 0 || len > (17 << 20) || frame.try_reserve_exact(len).is_err() {
            return std::ptr::null_mut();
        }
        frame.resize(len, 0);
        RESERVED.set(true);
        frame.as_mut_ptr()
    })
}

/// Consume one reserved frame. Retrieve response bytes through tenka_reply.
/// Repeated headers are delivered independently through response_header.
#[allow(unsafe_code, reason = "unique Wasm export name")]
#[unsafe(no_mangle)]
pub extern "C" fn tenka_send() -> u64 {
    FRAME.with_borrow_mut(|frame| {
        if !RESERVED.replace(false) {
            return 400u64 << 32;
        }
        let (status, body) = dispatch(frame, usize::MAX);
        let result = (u64::from(status) << 32) | body.len() as u64;
        *frame = body;
        result
    })
}

#[allow(unsafe_code, reason = "unique Wasm export name")]
#[unsafe(no_mangle)]
pub extern "C" fn tenka_reply() -> *const u8 {
    FRAME.with_borrow(|frame| frame.as_ptr())
}

#[cfg(feature = "aws-lambda")]
mod lambda;
#[cfg(feature = "aws-lambda")]
thread_local! {
    static PENDING:std::cell::Cell<u32>=const{std::cell::Cell::new(0)};
}
