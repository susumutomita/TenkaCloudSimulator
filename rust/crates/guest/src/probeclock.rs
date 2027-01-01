//! Per-process, platform-labelled monotonic probe clock. The authenticated
//! transport cannot establish a shared clock between different machines.
mod http;
pub mod platform;
#[cfg(test)]
mod tests;
pub use platform::{bootstrap_inherited, close_inherited_executable, new};

use anyhow::{Result, ensure};
use hmac::{Hmac, KeyInit, Mac};
use serde::Serialize;
use sha2_mac::Sha256;
use std::{
    fmt::Write,
    io::Read,
    time::{Duration, Instant},
};

pub const PROTOCOL: i32 = 2;
pub const MAX_VALIDITY: Duration = Duration::from_secs(30);
pub const MAX_TICKS: i64 = (1 << 53) - 1;
pub const LINUX_MONOTONIC: &str = "linux-clock-monotonic";
pub const DARWIN_UPTIME_RAW: &str = "darwin-clock-uptime-raw";
pub const ERR_CLOCK: &str = "unqualified probe clock";
const DAY_MS: i64 = 86_400_000;

// No debug output: the key is private to this process and its launcher.
pub struct Clock {
    kind: String,
    domain: String,
    key: [u8; 32],
    anchor: Instant,
    ticks: i64,
}

/// Write only to the private inherited channel. Never an HTTP response.
#[derive(Serialize)]
pub struct Bootstrap {
    pub version: i32,
    pub domain: String,
    pub key: String,
    pub clock: String,
}

#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
pub struct Sample {
    pub version: i32,
    pub domain: String,
    pub nonce: String,
    pub ticks_ms: i64,
    pub valid_until_ms: i64,
    pub mac: String,
}

fn hex(bytes: &[u8]) -> String {
    let mut value = String::with_capacity(2 * bytes.len());
    for b in bytes {
        write!(value, "{b:02x}").expect("writing hex to string");
    }
    value
}

fn valid_nonce(value: &str) -> bool {
    value.len() == 64 && value.bytes().all(|b| matches!(b,b'0'..=b'9' | b'a'..=b'f'))
}

impl Clock {
    // Instant is monotonic by construction. Wall timestamps cannot enter
    // this API, including those decoded from serialized samples.
    fn new_platform(
        anchor: Instant,
        ticks: i64,
        mut entropy: impl Read,
        kind: &str,
    ) -> Result<Self> {
        ensure!(
            matches!(kind, LINUX_MONOTONIC | DARWIN_UPTIME_RAW) && (1..=MAX_TICKS).contains(&ticks),
            ERR_CLOCK
        );
        let mut id = [0; 16];
        let mut key = [0; 32];
        entropy.read_exact(&mut id)?;
        entropy.read_exact(&mut key)?;
        Ok(Self {
            kind: kind.into(),
            domain: format!("mono-{}", hex(&id)),
            key,
            anchor,
            ticks,
        })
    }

    pub fn bootstrap(&self) -> Bootstrap {
        Bootstrap {
            version: PROTOCOL,
            domain: self.domain.clone(),
            key: hex(&self.key),
            clock: self.kind.clone(),
        }
    }
    pub fn domain(&self) -> &str {
        &self.domain
    }
    #[expect(
        clippy::disallowed_methods,
        reason = "sampling the qualified native monotonic clock"
    )]
    pub fn now_ms(&self) -> i64 {
        self.ticks + self.anchor.elapsed().as_millis() as i64
    }

    pub fn time_at(&self, ms: i64) -> Result<Instant> {
        ensure!((1..=MAX_TICKS).contains(&ms), ERR_CLOCK);
        let delta = ms - self.ticks;
        ensure!((-DAY_MS..=DAY_MS).contains(&delta), ERR_CLOCK);
        let duration = Duration::from_millis(delta.unsigned_abs());
        let value = if delta < 0 {
            self.anchor.checked_sub(duration)
        } else {
            self.anchor.checked_add(duration)
        };
        value.ok_or_else(|| anyhow::anyhow!(ERR_CLOCK))
    }

    pub fn millis(&self, t: Instant) -> Result<i64> {
        let delta = if t >= self.anchor {
            (t - self.anchor).as_millis() as i128
        } else {
            // Negative offsets round down, including sub-millisecond values.
            -((self.anchor - t).as_nanos().div_ceil(1_000_000) as i128)
        };
        let value = i128::from(self.ticks) + delta;
        ensure!((1..=i128::from(MAX_TICKS)).contains(&value), ERR_CLOCK);
        Ok(value as i64)
    }

    fn authenticate(&self, header: &str, body: &[u8]) -> String {
        let mut mac = Hmac::<Sha256>::new_from_slice(&self.key).expect("fixed-length HMAC key");
        mac.update(header.as_bytes());
        mac.update(body);
        hex(&mac.finalize().into_bytes())
    }

    #[expect(
        clippy::disallowed_methods,
        reason = "sampling the qualified native monotonic clock"
    )]
    pub fn sample(&self, nonce: &str) -> Result<Sample> {
        self.sample_at(nonce, Instant::now())
    }
    fn sample_at(&self, nonce: &str, now: Instant) -> Result<Sample> {
        ensure!(valid_nonce(nonce), ERR_CLOCK);
        let ticks_ms = self.ticks + now.duration_since(self.anchor).as_millis() as i64;
        let valid_until_ms = ticks_ms + MAX_VALIDITY.as_millis() as i64;
        let header = format!(
            "TCS-CLOCK-2\n{}\n{nonce}\n{ticks_ms}\n{valid_until_ms}\n",
            self.domain
        );
        Ok(Sample {
            version: PROTOCOL,
            domain: self.domain.clone(),
            nonce: nonce.into(),
            ticks_ms,
            valid_until_ms,
            mac: self.authenticate(&header, &[]),
        })
    }
}
