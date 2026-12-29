//! Platform services supplied by the embedding application.
use std::{future::Future, pin::Pin, time::Duration};

#[cfg(not(target_family = "wasm"))]
pub type Task = Pin<Box<dyn Future<Output = ()> + Send>>;
#[cfg(target_family = "wasm")]
pub type Task = Pin<Box<dyn Future<Output = ()>>>;

pub trait Host {
    fn unix_millis(&self) -> i64;
    fn elapsed(&self) -> Duration;
    fn random(&self, bytes: &mut [u8]) -> Result<(), String>;
    fn sleep(&self, duration: Duration) -> Task;
    fn spawn(&self, task: Task);
    fn log(&self, line: &str);
}
pub mod schema;
