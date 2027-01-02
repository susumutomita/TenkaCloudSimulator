//! The threads that talk with the emulator.
use anyhow::Result;
use tokio::runtime::{Handle, Runtime};

/// A request can wait for an answer of the emulator while it holds the database, and a
/// thread of the program's own runtime can wait for the database. If that one had to
/// receive the answer, both would wait for ever.
pub struct Threads(Option<Runtime>);

impl Threads {
    pub fn start() -> Result<(Self, Handle)> {
        let mut builder = tokio::runtime::Builder::new_multi_thread();
        let builder = builder.worker_threads(2).thread_name("beside-emulator");
        let runtime = builder.enable_all().build()?;
        let handle = runtime.handle().clone();
        Ok((Self(Some(runtime)), handle))
    }
}

impl Drop for Threads {
    /// The end of a start that failed happens inside of the other runtime, which may not
    /// wait for this one.
    fn drop(&mut self) {
        if let Some(runtime) = self.0.take() {
            runtime.shutdown_background();
        }
    }
}
