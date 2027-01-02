//! The threads of a part. Its end waits for them.
use std::sync::{Arc, Condvar, Mutex, PoisonError};

#[derive(Clone, Default)]
pub struct Crew(Arc<(Mutex<usize>, Condvar)>);

/// One thread at work, or one that could not start.
struct Member(Crew);

impl Drop for Member {
    fn drop(&mut self) {
        *self.0.0.0.lock().unwrap_or_else(PoisonError::into_inner) -= 1;
        self.0.0.1.notify_all();
    }
}

impl Crew {
    /// Starts a thread. False if the system has no more of them.
    pub fn start(&self, name: &str, work: impl FnOnce() + Send + 'static) -> bool {
        *self.0.0.lock().unwrap_or_else(PoisonError::into_inner) += 1;
        let member = Member(self.clone());
        std::thread::Builder::new()
            .name(name.into())
            .spawn(move || {
                let _member = member;
                work();
            })
            .is_ok()
    }

    /// Returns when no thread works any more.
    pub fn wait(&self) {
        let mut working = self.0.0.lock().unwrap_or_else(PoisonError::into_inner);
        while *working != 0 {
            working = self
                .0
                .1
                .wait(working)
                .unwrap_or_else(PoisonError::into_inner);
        }
    }
}
