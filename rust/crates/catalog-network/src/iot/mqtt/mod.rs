//! MQTT 3.1.1 over WebSocket for clients that sign with IAM credentials:
//! https://docs.aws.amazon.com/iot/latest/developerguide/protocols.html
//! https://docs.oasis-open.org/mqtt/mqtt/v3.1.1/os/mqtt-v3.1.1-os.html
//!
//! These are the rules of a connection. The server moves the bytes: it reads
//! one packet at a time and lets a second task send the messages that wait.
mod broker;
mod opening;
mod packet;
mod session;
#[cfg(test)]
mod tests;

pub use super::{data::Caller, message::Message, rules::queue::Here};
pub use broker::{Broker, Client, End, Seat};
pub use opening::{names, open};
pub use packet::{Packet, size};
pub use session::{Connect, Step, Then, connect, delivery, enter, receive, retained, will};

use std::time::Duration;

// Documented limits: https://docs.aws.amazon.com/general/latest/gr/iot-core.html
const MAX_CLIENT_ID: usize = 128;
/// The filters of one SUBSCRIBE.
const MAX_FILTERS: usize = 8;
const MAX_SUBSCRIPTIONS: usize = 50;
/// The messages of QoS 1 that were sent and not acknowledged.
const MAX_IN_FLIGHT: usize = 100;
/// The seconds of a keep-alive.
const KEEP_ALIVE: std::ops::RangeInclusive<u16> = 30..=1200;
pub const LIFETIME: Duration = Duration::from_secs(24 * 60 * 60);

// Choices of the simulator.
const MAX_CONNECTIONS: usize = 100;
/// The connections of one identity before their CONNECT.
const MAX_OPENING: usize = 25;
const MAX_QUEUED: usize = 100;
const MAX_QUEUED_BYTES: usize = 1 << 20;
pub const MAX_FRAME: usize = 256 << 10;
const MAX_PACKET: usize = super::message::MAX_PAYLOAD + (1 << 10);
/// For the CONNECT, and for a peer to read a packet.
pub const WAIT: Duration = Duration::from_secs(10);
