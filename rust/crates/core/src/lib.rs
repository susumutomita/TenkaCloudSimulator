//! Platform services supplied by the embedding application.
use std::{future::Future, pin::Pin, time::Duration};

#[cfg(not(target_family = "wasm"))]
pub type Task = Pin<Box<dyn Future<Output = ()> + Send>>;
#[cfg(target_family = "wasm")]
pub type Task = Pin<Box<dyn Future<Output = ()>>>;

pub trait Host {
    fn unix_millis(&self) -> i64;
    /// Override when the embedding clock has finer resolution than milliseconds.
    fn unix_nanos(&self) -> i128 {
        i128::from(self.unix_millis()) * 1_000_000
    }
    fn elapsed(&self) -> Duration;
    fn random(&self, bytes: &mut [u8]) -> Result<(), String>;
    fn sleep(&self, duration: Duration) -> Task;
    /// Wait on the caller's blocking thread, independently of any task executor.
    /// A host without a synchronous timer must refuse a blocking operation.
    fn blocking_sleep(&self, _duration: Duration) -> Result<(), String> {
        Err("blocking sleep unavailable".into())
    }
    fn spawn(&self, task: Task);
    fn log(&self, line: &str);
}
pub mod clock;
pub mod id;
#[cfg(not(target_family = "wasm"))]
pub mod keys;
pub mod policy;
pub mod schema;
pub mod setting;
pub mod store;
