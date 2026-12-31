//! The Simulator worker supplies clock and entropy, and copies between two
//! distinct WebAssembly memories. Guest offsets are never host addresses.
use crate::wasi::{Answer, Stop};
use std::{borrow::Cow, marker::PhantomData, time::Duration};

// SAFETY: The trusted loader copies only the indicated extent synchronously
// without retaining either address or reentering the host. The caller owns
// the source or destination slice. A guest cannot import these functions.
#[allow(unsafe_code, reason = "trusted worker platform imports")]
#[link(wasm_import_module = "tenka")]
unsafe extern "C" {
    safe fn guest_read(guest: u32, host: *mut u8, length: usize) -> i32;
    safe fn guest_write(guest: u32, host: *const u8, length: usize) -> i32;
    safe fn random_word() -> i64;
    safe fn wall_ms() -> i64;
    safe fn monotonic_us() -> u64;
    safe fn answer_ms(ms: u32);
}

pub(crate) fn wall_nanos() -> u64 {
    wall_ms().max(0) as u64 * 1_000_000
}

pub(crate) fn answer(d: Duration) {
    answer_ms(d.as_millis() as u32);
}

#[derive(Clone, Copy, PartialEq, Eq, PartialOrd, Ord)]
pub(crate) struct Instant(Duration);

impl Instant {
    pub(crate) fn now() -> Self {
        Self(Duration::from_micros(monotonic_us()))
    }
    pub(crate) fn elapsed(self) -> Duration {
        Self::now().saturating_duration_since(self)
    }
    pub(crate) fn checked_add(self, d: Duration) -> Option<Self> {
        self.0.checked_add(d).map(Self)
    }
    pub(crate) fn saturating_duration_since(self, previous: Self) -> Duration {
        self.0.saturating_sub(previous.0)
    }
}

#[derive(Default)]
pub(crate) struct Guest<'a>(PhantomData<&'a mut [u8]>);

fn offset(at: u64, len: usize) -> Result<u32, Stop> {
    let at = u32::try_from(at).map_err(|_| Stop::FAULT)?;
    at.checked_add(len as u32).ok_or(Stop::FAULT)?;
    Ok(at)
}

impl Guest<'_> {
    pub(crate) fn take(&self, at: u64, len: u64) -> Result<Cow<'_, [u8]>, Stop> {
        // Only scalar fields, paths, and the bounded output stream cross here.
        // No guest-supplied length can reserve an interpreter-sized host buffer.
        if len > 1 << 20 {
            return Err(Stop::FAULT);
        }
        let at = offset(at, len as usize)?;
        let mut data = vec![0; len as usize];
        if guest_read(at, data.as_mut_ptr(), data.len()) != 1 {
            return Err(Stop::FAULT);
        }
        Ok(Cow::Owned(data))
    }
    pub(crate) fn write(&mut self, at: u64, bytes: &[u8]) -> Answer {
        if guest_write(offset(at, bytes.len())?, bytes.as_ptr(), bytes.len()) == 1 {
            Ok(())
        } else {
            Err(Stop::FAULT)
        }
    }
    pub(crate) fn random(&mut self, mut at: u64, mut len: u64) -> Answer {
        let mut block = [0u8; 1024];
        while len > 0 {
            let n = len.min(block.len() as u64) as usize;
            for part in block[..n].chunks_mut(4) {
                let word = u32::try_from(random_word()).map_err(|_| Stop(29))?;
                part.copy_from_slice(&word.to_le_bytes()[..part.len()]);
            }
            self.write(at, &block[..n])?;
            at += n as u64;
            len -= n as u64;
        }
        Ok(())
    }
}
