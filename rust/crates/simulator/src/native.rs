//! OS implementation of the embedding boundary.
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};
use tenka_sim_core::{Host, Task};

pub struct NativeHost(Instant);

#[expect(clippy::disallowed_methods, reason = "native host monotonic clock")]
impl Default for NativeHost {
    fn default() -> Self {
        Self(Instant::now())
    }
}

#[expect(
    clippy::disallowed_methods,
    clippy::disallowed_macros,
    reason = "native platform services"
)]
impl Host for NativeHost {
    fn unix_millis(&self) -> i64 {
        self.unix_nanos().div_euclid(1_000_000) as i64
    }
    fn unix_nanos(&self) -> i128 {
        SystemTime::now().duration_since(UNIX_EPOCH).map_or_else(
            |e| -(e.duration().as_nanos() as i128),
            |d| d.as_nanos() as i128,
        )
    }
    fn elapsed(&self) -> Duration {
        self.0.elapsed()
    }
    fn random(&self, bytes: &mut [u8]) -> Result<(), String> {
        getrandom::fill(bytes).map_err(|e| e.to_string())
    }
    fn sleep(&self, duration: Duration) -> Task {
        Box::pin(tokio::time::sleep(duration))
    }
    fn blocking_sleep(&self, duration: Duration) -> Result<(), String> {
        std::thread::sleep(duration);
        Ok(())
    }
    fn spawn(&self, task: Task) {
        drop(tokio::spawn(task));
    }
    fn log(&self, line: &str) {
        eprintln!("{line}");
    }
}
