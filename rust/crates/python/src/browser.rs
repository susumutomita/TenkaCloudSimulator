//! Host module for one interpreter in an isolated worker. The worker owns
//! the independent wall-time cutoff, including while no WASI calls occur.
//! The interpreter has no access to this module's memory or its imports.
pub(crate) mod platform;

use crate::{
    exchange::{Channel, MAX_OUTPUT},
    execution::{Termination, capture},
    frame, pinned,
    tree::Files,
    wasi::{Guest, Host, Instant, Stop},
};
use anyhow::{Context, Result, ensure};
use std::{cell::RefCell, sync::Arc};

const BOOTSTRAP: &str = include_str!("../../../../internal/workload/python/bootstrap.py");
const INVALID: i32 = 28;
const SEND: i32 = -1;
const SLEEP: i32 = -2;
// -3 is returned directly by fd_read on a missing provider reply.
const DEADLINE: i32 = -4;
const LIBRARY: usize = 2_611_445;
const MAX_INPUT: usize = 4 << 20;

#[derive(Default)]
struct State {
    buffer: Vec<u8>,
    host: Option<Host>,
    awaiting_reply: bool,
    sleep: u32,
}

thread_local! {
    static STATE: RefCell<State> = RefCell::new(State::default());
}

impl State {
    fn start(&mut self, library: usize, input: usize) -> Result<()> {
        ensure!(
            self.host.is_none()
                && library == LIBRARY
                && input <= MAX_INPUT
                && library + input == self.buffer.len(),
            "invalid start"
        );
        let (archive, bytes) = self.buffer.split_at(library);
        let task = frame::decode(bytes)?;
        let library = pinned::library(archive)?;
        let limit = Instant::now()
            .checked_add(task.timeout)
            .context("invalid deadline")?;
        let mut host = Host::new(
            Files([Arc::new(library), Arc::new(task.tree)]),
            BOOTSTRAP,
            task.stdin,
            limit,
            MAX_OUTPUT,
        );
        host.environment = task.environment;
        host.answer = task.answer;
        host.exchange = task.capabilities.then(Channel::new);
        self.host = Some(host);
        self.buffer = Vec::new();
        self.awaiting_reply = false;
        self.sleep = 0;
        Ok(())
    }

    fn call(&mut self, name_len: usize, argc: usize) -> i32 {
        let Some(host) = self.host.as_mut() else {
            return INVALID;
        };
        if Instant::now() >= host.deadline {
            return DEADLINE;
        }
        if self.awaiting_reply
            || argc > 9
            || name_len > 64
            || self.buffer.len() != argc * 8 + name_len
        {
            return INVALID;
        }
        let (params, raw) = self.buffer.split_at(argc * 8);
        let Ok(name) = std::str::from_utf8(raw) else {
            return INVALID;
        };
        if !Host::accepts(name) || name == "proc_exit" {
            return INVALID;
        }
        let mut args = [0u64; 9];
        for (slot, bytes) in args.iter_mut().zip(params.as_chunks::<8>().0) {
            *slot = u64::from_le_bytes(*bytes);
        }
        let result = host.call(&mut Guest::default(), name, &args[..argc]);
        self.buffer.clear();
        if let Err(Stop(code)) = result {
            return code;
        }
        if let Some(request) = host.exchange.as_mut().and_then(|c| c.request.take()) {
            self.buffer = request;
            self.awaiting_reply = true;
            return SEND;
        }
        self.sleep = std::mem::take(&mut host.sleep_ms);
        if self.sleep != 0 { SLEEP } else { 0 }
    }

    fn reply(&mut self, length: usize) -> Result<()> {
        ensure!(
            self.awaiting_reply && self.buffer.len() == length,
            "unexpected reply"
        );
        let channel = self
            .host
            .as_mut()
            .and_then(|h| h.exchange.as_mut())
            .context("missing channel")?;
        if channel.respond(std::mem::take(&mut self.buffer)).is_err() {
            channel.failed = true;
            anyhow::bail!("invalid reply")
        }
        self.awaiting_reply = false;
        Ok(())
    }

    fn finish(&mut self, status: i32, exit: Option<i32>) -> Result<()> {
        let mut host = self.host.take().context("not running")?;
        if let Some(channel) = host.exchange.as_mut() {
            channel.failed |= self.awaiting_reply;
        }
        let interrupted = match status {
            -2 if host.answer_timed_out => Some(Termination::Answer),
            -2 => Some(Termination::Deadline),
            -3 => Some(Termination::Cancelled),
            _ => None,
        };
        let call = if status < 0 {
            Err(anyhow::anyhow!("interpreter stopped"))
        } else {
            Ok(())
        };
        self.buffer = frame::encode(capture(host, exit, call, interrupted))?;
        self.sleep = 0;
        Ok(())
    }
}

/// The trusted worker writes only within the requested length, before
/// making the corresponding start, WASI or reply call. Calls may move memory.
#[allow(unsafe_code, reason = "unique worker export name")]
#[unsafe(no_mangle)]
pub extern "C" fn python_buffer(length: usize) -> *mut u8 {
    STATE.with_borrow_mut(|s| {
        s.sleep = 0;
        s.buffer.clear();
        let max = if s.host.is_none() {
            LIBRARY + MAX_INPUT
        } else if s.awaiting_reply {
            64 << 10
        } else {
            9 * 8 + 64
        };
        if length > max {
            return std::ptr::null_mut();
        }
        s.buffer.resize(length, 0);
        s.buffer.as_mut_ptr()
    })
}

#[allow(unsafe_code, reason = "unique worker export name")]
#[unsafe(no_mangle)]
pub extern "C" fn python_ptr() -> *const u8 {
    STATE.with_borrow(|s| s.buffer.as_ptr())
}

#[allow(unsafe_code, reason = "unique worker export name")]
#[unsafe(no_mangle)]
pub extern "C" fn python_len() -> usize {
    STATE.with_borrow(|s| {
        if s.sleep == 0 {
            s.buffer.len()
        } else {
            s.sleep as usize
        }
    })
}

#[allow(unsafe_code, reason = "unique worker export name")]
#[unsafe(no_mangle)]
pub extern "C" fn python_start(library: usize, input: usize) -> i32 {
    STATE.with_borrow_mut(|s| i32::from(s.start(library, input).is_err()))
}

#[allow(unsafe_code, reason = "unique worker export name")]
#[unsafe(no_mangle)]
pub extern "C" fn python_wasi(name_len: usize, argc: usize) -> i32 {
    STATE.with_borrow_mut(|s| s.call(name_len, argc))
}

#[allow(unsafe_code, reason = "unique worker export name")]
#[unsafe(no_mangle)]
pub extern "C" fn python_reply(length: usize) -> i32 {
    STATE.with_borrow_mut(|s| i32::from(s.reply(length).is_err()))
}

#[allow(unsafe_code, reason = "unique worker export name")]
#[unsafe(no_mangle)]
pub extern "C" fn python_finish(status: i32) -> i32 {
    STATE.with_borrow_mut(|s| i32::from(s.finish(status, None).is_err()))
}

/// A proc_exit argument includes the entire signed i32 range, including
/// values which the worker reserves for cancellation or timeout.
#[allow(unsafe_code, reason = "unique worker export name")]
#[unsafe(no_mangle)]
pub extern "C" fn python_exit(code: i32) -> i32 {
    STATE.with_borrow_mut(|s| i32::from(s.finish(0, Some(code)).is_err()))
}
