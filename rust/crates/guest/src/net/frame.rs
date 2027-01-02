//! QEMU socket-netdev framing without FCS or offload headers: four bytes of
//! length, then the frame. Values only. The owner reads and writes the stream.
use std::fmt;
#[cfg(test)]
mod tests;

pub const MIN_FRAME_BYTES: usize = 14;
pub const MAX_FRAME_BYTES: usize = super::MAX_FRAME_BYTES;
const HEADER: usize = 4;

/// The stream has no mark to start again from, so this is its end.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct SizeError;
impl fmt::Display for SizeError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("guest Ethernet frame length out of bounds")
    }
}
impl std::error::Error for SizeError {}

/// Take the first whole frame off the received bytes. None asks for more.
pub fn split<'a>(held: &mut &'a [u8]) -> Result<Option<&'a [u8]>, SizeError> {
    let Some((header, rest)) = held.split_first_chunk::<HEADER>() else {
        return Ok(None);
    };
    let len = u32::from_be_bytes(*header) as usize;
    if !(MIN_FRAME_BYTES..=MAX_FRAME_BYTES).contains(&len) {
        return Err(SizeError);
    }
    let Some((frame, rest)) = rest.split_at_checked(len) else {
        return Ok(None);
    };
    *held = rest;
    Ok(Some(frame))
}

/// The bytes of one frame, which the owner must write as a whole.
pub fn pack(frame: &[u8]) -> Result<Vec<u8>, SizeError> {
    if !(MIN_FRAME_BYTES..=MAX_FRAME_BYTES).contains(&frame.len()) {
        return Err(SizeError);
    }
    let mut packet = Vec::with_capacity(HEADER + frame.len());
    packet.extend((frame.len() as u32).to_be_bytes());
    packet.extend(frame);
    Ok(packet)
}
