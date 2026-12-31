//! One engine per team. All calls that can wake a pull must use this instance.
//! SQLite is held only for a single attempt, never while awaiting the host.
use super::*;
use std::{
    future::poll_fn,
    sync::{Arc, Mutex},
    task::{Poll, Waker},
    time::Duration,
};

const WINDOW: Duration = Duration::from_secs(10);
const CAP: usize = 32;
struct Signals {
    generation: u64,
    stopped: bool,
    slots: [Option<Waker>; CAP],
}
impl Signals {
    fn notify(&mut self) -> Vec<Waker> {
        self.generation = self.generation.wrapping_add(1);
        self.slots.iter().flatten().cloned().collect()
    }
}
struct Registration<'a> {
    signals: &'a Mutex<Signals>,
    slot: usize,
}
impl Drop for Registration<'_> {
    fn drop(&mut self) {
        self.signals.lock().unwrap_or_else(|e| e.into_inner()).slots[self.slot] = None;
    }
}

pub struct Engine {
    db: Arc<Mutex<Connection>>,
    signals: Mutex<Signals>,
}
impl Engine {
    pub fn new(db: Arc<Mutex<Connection>>) -> Self {
        Self {
            db,
            signals: Mutex::new(Signals {
                generation: 0,
                stopped: false,
                slots: Default::default(),
            }),
        }
    }
    fn notify(&self, stop: bool) {
        let wake = {
            let mut state = self.signals.lock().unwrap_or_else(|e| e.into_inner());
            state.stopped |= stop;
            state.notify()
        };
        for waker in wake {
            waker.wake()
        }
    }
    pub fn stop(&self) {
        self.notify(true)
    }
    pub async fn handle<H: Host>(
        &self,
        host: &H,
        actor: &str,
        req: &Request<Vec<u8>>,
    ) -> Response<Vec<u8>> {
        let start = host.elapsed();
        let mut ticket: Option<Registration<'_>> = None;
        loop {
            // Observe before leasing to close the gap between commit and waiter registration.
            let generation = self
                .signals
                .lock()
                .unwrap_or_else(|e| e.into_inner())
                .generation;
            let mut wait = None;
            let reply = {
                let Ok(mut db) = self.db.lock() else {
                    return Response::builder().status(500).body(Vec::new()).unwrap();
                };
                attempt(&mut db, host, actor, req, Some(&mut wait))
            };
            let wake = reply.extensions().get::<super::WakePulls>().is_some();
            if wake {
                self.notify(false);
            }
            if !reply.status().is_success() {
                return reply;
            }
            let Some(delay) = wait else {
                if !wake && req.method() != "GET" && !req.uri().path().ends_with(":pull") {
                    self.notify(false)
                }
                return reply;
            };
            let remaining = WINDOW.saturating_sub(host.elapsed().saturating_sub(start));
            if remaining.is_zero() {
                return reply;
            }
            let mut timer = host.sleep(delay.min(remaining));
            let retry = poll_fn(|cx| {
                {
                    let mut state = self.signals.lock().unwrap_or_else(|e| e.into_inner());
                    if state.stopped {
                        return Poll::Ready(false);
                    }
                    if state.generation != generation {
                        return Poll::Ready(true);
                    }
                    let slot = if let Some(t) = &ticket {
                        t.slot
                    } else if let Some(slot) = state.slots.iter().position(Option::is_none) {
                        ticket = Some(Registration {
                            signals: &self.signals,
                            slot,
                        });
                        slot
                    } else {
                        return Poll::Ready(false);
                    };
                    state.slots[slot] = Some(cx.waker().clone());
                }
                timer.as_mut().poll(cx).map(|_| true)
            })
            .await;
            if !retry {
                return reply;
            }
        }
    }
}
