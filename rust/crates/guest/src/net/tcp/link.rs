//! One input and at most one output per poll. Ethernet addresses come only
//! from the immutable binding. The stack has no ARP or host network device.
use super::*;
use smoltcp::phy::{self, Device, DeviceCapabilities, Medium};

#[derive(Default)]
pub(super) struct Link<'a> {
    pub input: Option<&'a [u8]>,
    pub output: Option<Vec<u8>>,
}
pub(super) struct Rx<'a>(&'a [u8]);
pub(super) struct Tx<'a>(&'a mut Option<Vec<u8>>);
impl phy::RxToken for Rx<'_> {
    fn consume<R, F: FnOnce(&[u8]) -> R>(self, f: F) -> R {
        f(self.0)
    }
}
impl phy::TxToken for Tx<'_> {
    fn consume<R, F: FnOnce(&mut [u8]) -> R>(self, len: usize, f: F) -> R {
        let frame = self.0.insert(vec![0; 14 + len]);
        f(&mut frame[14..])
    }
}
impl Device for Link<'_> {
    type RxToken<'a>
        = Rx<'a>
    where
        Self: 'a;
    type TxToken<'a>
        = Tx<'a>
    where
        Self: 'a;
    fn capabilities(&self) -> DeviceCapabilities {
        let mut caps = DeviceCapabilities::default();
        caps.medium = Medium::Ip;
        caps.max_transmission_unit = MAX_FRAME_BYTES - 14;
        caps
    }
    fn receive(&mut self, _: Instant) -> Option<(Rx<'_>, Tx<'_>)> {
        if self.output.is_some() {
            return None;
        }
        Some((Rx(self.input.take()?), Tx(&mut self.output)))
    }
    fn transmit(&mut self, _: Instant) -> Option<Tx<'_>> {
        self.output.is_none().then_some(Tx(&mut self.output))
    }
}
