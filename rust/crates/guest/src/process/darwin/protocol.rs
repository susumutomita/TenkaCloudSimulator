//! Private, one-way supervisor receipts. The owner never sends a PID.
use std::io::Read;
pub(super) const ARG: &str = "__tenkacloud-guest-supervisor";
pub(super) const CONTROL: i32 = 4;
pub(super) const START: u8 = b'S';
pub(super) const FAILURE: u8 = b'E';
pub(super) const START_FAILED: i32 = 127;
pub(super) const PROTOCOL_ERROR: i32 = 70;

#[derive(PartialEq, Eq, Debug)]
pub(super) enum Start {
    Confirmed,
    Failed,
    Uncertain,
}
pub(super) fn start_receipt(mut stream: impl Read, closed: bool) -> Start {
    let mut first = [0];
    if stream.read_exact(&mut first).is_err() {
        return Start::Uncertain;
    }
    match first[0] {
        START if closed => Start::Confirmed,
        FAILURE => Start::Failed,
        _ => Start::Uncertain,
    }
}
pub(super) fn receipt(code: i32) -> [u8; 5] {
    let [a, b, c, d] = code.to_be_bytes();
    [b'R', a, b, c, d]
}
pub(super) fn reaped(mut stream: impl Read, status: i32) -> Option<i32> {
    let mut bytes = [0; 5];
    stream.read_exact(&mut bytes).ok()?;
    let [b'R', a, b, c, d] = bytes else {
        return None;
    };
    (status == 0).then(|| i32::from_be_bytes([a, b, c, d]))
}
#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn start_requires_exact_receipt_and_released_endpoint() {
        assert_eq!(start_receipt(&b"S"[..], true), Start::Confirmed);
        assert_eq!(start_receipt(&b"E"[..], true), Start::Failed);
        assert_eq!(start_receipt(&b"S"[..], false), Start::Uncertain);
        assert_eq!(start_receipt(&b""[..], true), Start::Uncertain);
        assert_eq!(start_receipt(&b"R"[..], true), Start::Uncertain);
    }
    #[test]
    fn terminated_and_reaped_are_different() {
        for code in [-1, 0, 7, 255] {
            let raw = receipt(code);
            assert_eq!(reaped(&raw[..], 0), Some(code));
            for i in 0..5 {
                assert_eq!(reaped(&raw[..i], 0), None);
            }
            assert_eq!(reaped(&raw[..], PROTOCOL_ERROR), None);
        }
        assert_eq!(reaped(&b"E0000"[..], 0), None);
        assert_eq!(receipt(-1), [b'R', 255, 255, 255, 255]);
        assert_eq!(receipt(7), [b'R', 0, 0, 0, 7]);
    }
}
