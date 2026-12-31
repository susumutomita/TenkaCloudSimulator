//! A frame is borrowed only during a synchronous call. The worker copies
//! invocation bytes out before waiting and supplies a fresh frame to resume.
use super::*;

#[allow(unsafe_code, reason = "unique Wasm export name")]
#[unsafe(no_mangle)]
pub extern "C" fn tenka_pending() -> u32 {
    PENDING.replace(0)
}

#[allow(unsafe_code, reason = "unique Wasm export name")]
#[unsafe(no_mangle)]
pub extern "C" fn tenka_timeout(id: u32) -> u32 {
    INSTANCE.with_borrow(|slot| slot.as_ref().map_or(0, |sim| sim.worker_timeout(id)))
}

fn invoke(action: impl FnOnce(&Simulator<Worker>, &[u8]) -> Option<(u32, Vec<u8>)>) -> u64 {
    FRAME.with_borrow_mut(|frame| {
        let input = if RESERVED.replace(false) {
            frame.as_slice()
        } else {
            &[]
        };
        let (status, body) = INSTANCE
            .with_borrow(|slot| slot.as_ref().and_then(|sim| action(sim, input)))
            .unwrap_or((404, Vec::new()));
        frame.fill(0);
        *frame = body;
        (u64::from(status) << 32) | frame.len() as u64
    })
}

#[allow(unsafe_code, reason = "unique Wasm export name")]
#[unsafe(no_mangle)]
pub extern "C" fn tenka_exchange(id: u32) -> u64 {
    invoke(|sim, bytes| {
        if bytes.is_empty() {
            return None;
        }
        sim.worker_exchange(id, bytes).map(|reply| (200, reply))
    })
}

#[allow(unsafe_code, reason = "unique Wasm export name")]
#[unsafe(no_mangle)]
pub extern "C" fn tenka_finish(id: u32) -> u64 {
    invoke(|sim, bytes| {
        sim.worker_complete(id, Some(bytes))
            .map(|r| render(r, usize::MAX))
    })
}

#[allow(unsafe_code, reason = "unique Wasm export name")]
#[unsafe(no_mangle)]
pub extern "C" fn tenka_cancel(id: u32) -> u64 {
    invoke(|sim, _| sim.worker_complete(id, None).map(|r| render(r, usize::MAX)))
}
