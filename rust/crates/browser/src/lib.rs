//! Bounded, single-worker bridge used by the Node replay adapter.
//! The host writes METHOD SP URI into the transfer buffer, calls dispatch,
//! then reads the response body from the same buffer before the next call.
#![cfg(target_arch = "wasm32")]
use std::cell::RefCell;

const CAPACITY: usize = 8192;
thread_local! {
    static BUFFER: RefCell<[u8; CAPACITY]> = const { RefCell::new([0; CAPACITY]) };
}

// SAFETY: these two names belong exclusively to this final Wasm cdylib.
#[allow(unsafe_code, reason = "unique Wasm export name")]
#[unsafe(no_mangle)]
pub extern "C" fn tenka_buffer() -> *mut u8 {
    BUFFER.with_borrow_mut(|buffer| buffer.as_mut_ptr())
}

/// High 16 bits: HTTP status. Low 16 bits: body length.
#[allow(unsafe_code, reason = "unique Wasm export name")]
#[unsafe(no_mangle)]
pub extern "C" fn tenka_dispatch(len: usize) -> u32 {
    BUFFER.with_borrow_mut(|buffer| {
        let Some(input) = buffer.get(..len) else {
            return 414 << 16;
        };
        let Some((method, uri)) = std::str::from_utf8(input)
            .ok()
            .and_then(|s| s.split_once(' '))
        else {
            return 400 << 16;
        };
        let Ok(request) = http::Request::builder().method(method).uri(uri).body(()) else {
            return 400 << 16;
        };
        let response = tenka_simulator::handle_public(&request);
        let body = response.body();
        let Some(output) = buffer.get_mut(..body.len()) else {
            return 500 << 16;
        };
        output.copy_from_slice(body);
        (u32::from(response.status().as_u16()) << 16) | body.len() as u32
    })
}

thread_local! {
    static DATABASE: RefCell<Option<tenka_simulator::schema::Database>> = const {RefCell::new(None)};
}

// SAFETY: the browser cdylib exclusively owns this export.
#[allow(unsafe_code, reason = "unique Wasm export name")]
#[unsafe(no_mangle)]
pub extern "C" fn tenka_start() -> i32 {
    DATABASE.with_borrow_mut(|state| {
        if state.is_some() {
            return 409;
        }
        match tenka_simulator::schema::memory(&Default::default()) {
            Ok(db) => {
                *state = Some(db);
                200
            }
            Err(_) => 500,
        }
    })
}
