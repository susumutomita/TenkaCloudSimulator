//! A pull without messages waits on the caller's thread. The database is held
//! for a single attempt only, so that a publisher can commit in between.
use super::*;
use std::{
    sync::{
        Mutex,
        atomic::{AtomicUsize, Ordering},
    },
    time::Duration,
};

const WINDOW: Duration = Duration::from_secs(10);
const STEP: Duration = Duration::from_millis(50);
/// The pulls that wait at once in this process. One more answers at once.
const SEATS: usize = 32;
static WAITING: AtomicUsize = AtomicUsize::new(0);

struct Seat;
impl Seat {
    fn take() -> Option<Self> {
        // A seat gives its place back when it is dropped, also the one too many.
        let taken = WAITING.fetch_add(1, Ordering::AcqRel);
        (taken < SEATS).then_some(Self)
    }
}
impl Drop for Seat {
    fn drop(&mut self) {
        WAITING.fetch_sub(1, Ordering::AcqRel);
    }
}

pub fn handle(
    state: &Mutex<Connection>,
    host: &dyn Host,
    actor: &str,
    req: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    let gone = || {
        req.extensions()
            .get::<std::sync::Arc<std::sync::atomic::AtomicBool>>()
            .is_some_and(|closed| closed.load(Ordering::Acquire))
    };
    let start = host.elapsed();
    let mut seat = None;
    loop {
        let mut wait = None;
        let reply = match state.lock() {
            Ok(mut db) => attempt(&mut db, host, actor, req, &mut wait),
            Err(_) => failed(INTERNAL),
        };
        let Some(delay) = wait.filter(|_| reply.status().is_success()) else {
            return reply;
        };
        if seat.is_none() {
            seat = Seat::take();
        }
        let left = WINDOW.saturating_sub(host.elapsed().saturating_sub(start));
        if seat.is_none() || left.is_zero() || gone() {
            return reply;
        }
        if host.blocking_sleep(delay.min(left).min(STEP)).is_err() {
            return failed(INTERNAL);
        }
    }
}
