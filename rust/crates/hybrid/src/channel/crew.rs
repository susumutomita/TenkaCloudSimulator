//! The threads of a part. Its end waits for all of them.
#![expect(
    clippy::disallowed_methods,
    reason = "work beside an emulator runs on native threads that may block"
)]
use std::{
    sync::{Arc, Condvar, Mutex, PoisonError},
    thread,
};
use tokio::sync::watch;

#[derive(Clone, Default)]
pub struct Crew(Arc<(Mutex<usize>, Condvar)>);

/// Turns true when it goes away, even in a panic.
pub struct Finish(pub watch::Sender<bool>);

impl Drop for Finish {
    fn drop(&mut self) {
        self.0.send_replace(true);
    }
}

struct Member(Crew);

impl Drop for Member {
    fn drop(&mut self) {
        *self.0.0.0.lock().unwrap_or_else(PoisonError::into_inner) -= 1;
        self.0.0.1.notify_all();
    }
}

impl Crew {
    /// The name can have at most 15 bytes on Linux. Work that gets no thread is lost,
    /// so its owner must be able to repeat it.
    pub fn start(&self, name: &str, work: impl FnOnce() + Send + 'static) -> bool {
        *self.0.0.lock().unwrap_or_else(PoisonError::into_inner) += 1;
        let member = Member(self.clone());
        let started = thread::Builder::new().name(name.into()).spawn(move || {
            let _member = member;
            work();
        });
        started.is_ok()
    }

    pub fn wait(&self) {
        let working = self.0.0.lock().unwrap_or_else(PoisonError::into_inner);
        let _done = self
            .0
            .1
            .wait_while(working, |working| *working != 0)
            .unwrap_or_else(PoisonError::into_inner);
    }
}
