//! Per-engine admission, memory accounting and fair database turns for
//! native protocol clients. No socket or database lock is owned here.
use std::{
    sync::{Arc, Mutex, MutexGuard},
    time::Duration,
};
use tokio::{
    sync::{OwnedSemaphorePermit, Semaphore, watch},
    time::{Instant, sleep_until},
};

pub const MAX_OPEN: usize = 64;
pub const MAX_CLIENTS: usize = 200;
pub const MAX_UNSIGNED: usize = 50;
pub const MAX_HELD: usize = 128 << 20;
pub const FREE_HELD: usize = 64 << 10;
pub const SIGN_IN: Duration = Duration::from_secs(10);
pub const IDLE: Duration = Duration::from_secs(3600);
pub const HELD_IDLE: Duration = Duration::from_secs(300);
pub const WRITE: Duration = Duration::from_secs(30);
pub const TRANSACTION: Duration = Duration::from_secs(2);
pub const QUICK: Duration = Duration::from_millis(50);

fn lock<T>(mutex: &Mutex<T>) -> MutexGuard<'_, T> {
    mutex
        .lock()
        .unwrap_or_else(std::sync::PoisonError::into_inner)
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct Counts {
    pub clients: usize,
    pub unsigned: usize,
    pub accepted: i64,
    /// Bytes over each client's individual free allowance.
    pub held: usize,
}

struct Shared {
    counts: Mutex<Counts>,
    turn: Arc<Semaphore>,
    resume: Mutex<Option<Instant>>,
}

#[derive(Clone)]
pub struct Budget(Arc<Shared>);
impl Default for Budget {
    fn default() -> Self {
        Self(Arc::new(Shared {
            counts: Mutex::default(),
            turn: Arc::new(Semaphore::new(1)),
            resume: Mutex::default(),
        }))
    }
}
impl Budget {
    /// After closing all listeners, a blocking transaction can still own a turn.
    pub(super) async fn drain(&self) {
        drop(self.0.turn.acquire().await);
    }
    pub fn counts(&self) -> Counts {
        *lock(&self.0.counts)
    }
    pub fn port(&self) -> Port {
        Port(Arc::new(Endpoint {
            shared: self.0.clone(),
            turn: Arc::new(Semaphore::new(1)),
            closing: Mutex::new(false),
            closed: watch::channel(false).0,
        }))
    }
}

struct Endpoint {
    shared: Arc<Shared>,
    turn: Arc<Semaphore>,
    closing: Mutex<bool>,
    closed: watch::Sender<bool>,
}

#[derive(Clone)]
pub struct Port(Arc<Endpoint>);
impl Port {
    /// Closing and admission linearize against the same port lock.
    /// Existing clients keep their allocations until their final drop.
    pub fn close(&self) {
        *lock(&self.0.closing) = true;
        self.0.turn.close();
        self.0.closed.send_replace(true);
    }

    pub async fn cancelled(&self) {
        let mut signal = self.0.closed.subscribe();
        if !self.0.turn.is_closed() {
            let _ = signal.wait_for(|closed| *closed).await;
        }
    }

    pub fn admit(&self) -> Option<Client> {
        let sign_in_by = Instant::now() + SIGN_IN;
        let closing = lock(&self.0.closing);
        let mut counts = lock(&self.0.shared.counts);
        if *closing || counts.clients >= MAX_CLIENTS || counts.unsigned >= MAX_UNSIGNED {
            return None;
        }
        counts.accepted = counts.accepted.wrapping_add(1);
        counts.clients += 1;
        counts.unsigned += 1;
        Some(Client(Arc::new(Admission {
            port: self.0.clone(),
            number: counts.accepted,
            sign_in_by,
            state: Mutex::default(),
        })))
    }
}

#[derive(Default)]
struct State {
    signed: bool,
    held: usize,
    until: Option<Instant>,
}
struct Admission {
    port: Arc<Endpoint>,
    number: i64,
    sign_in_by: Instant,
    state: Mutex<State>,
}
impl Drop for Admission {
    fn drop(&mut self) {
        let state = lock(&self.state);
        let mut counts = lock(&self.port.shared.counts);
        counts.clients -= 1;
        counts.unsigned -= usize::from(!state.signed);
        counts.held -= state.held;
    }
}

#[derive(Clone)]
pub struct Client(Arc<Admission>);

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Closed;
impl std::fmt::Display for Closed {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("context canceled")
    }
}
impl std::error::Error for Closed {}

fn patience(held: usize) -> Duration {
    if held == 0 { IDLE } else { HELD_IDLE }
}

impl Client {
    pub fn number(&self) -> i64 {
        self.0.number
    }
    pub fn signed(&self) -> bool {
        lock(&self.0.state).signed
    }
    /// Called only after the protocol handler verifies the identity.
    /// Always lock client state before global counts.
    pub fn sign_in(&self) {
        let mut state = lock(&self.0.state);
        if !state.signed {
            lock(&self.0.port.shared.counts).unsigned -= 1;
            state.signed = true;
        }
    }

    /// Replace this client's charge, atomically refusing a reservation
    /// that would exceed the shared budget. Do not sum untrusted sizes.
    pub fn holds(&self, bytes: usize) -> bool {
        let counted = bytes.saturating_sub(FREE_HELD);
        let mut state = lock(&self.0.state);
        let mut counts = lock(&self.0.port.shared.counts);
        let other = counts.held - state.held;
        if counted > MAX_HELD - other {
            return false;
        }
        counts.held = other + counted;
        state.held = counted;
        true
    }
    pub fn patience(&self) -> Duration {
        patience(lock(&self.0.state).held)
    }
    pub fn sign_in_by(&self) -> Instant {
        self.0.sign_in_by
    }
    pub fn read_deadline(&self) -> Instant {
        let state = lock(&self.0.state);
        if state.signed {
            Instant::now() + patience(state.held)
        } else {
            self.sign_in_by()
        }
    }
    pub fn write_deadline(&self) -> Instant {
        Instant::now() + WRITE
    }
    pub fn closed(&self) -> bool {
        self.0.port.turn.is_closed()
    }
    pub async fn cancelled(&self) {
        Port(self.0.port.clone()).cancelled().await;
    }

    pub fn spent(&self) -> bool {
        self.spent_at(Instant::now())
    }
    fn spent_at(&self, now: Instant) -> bool {
        self.closed() || lock(&self.0.state).until.is_none_or(|until| now > until)
    }

    /// Only one client per port can queue for the shared semaphore.
    /// Both waits and any cooldown are interruptible. Dropping this future
    /// also releases any permits it already holds.
    pub async fn in_turn(&self) -> Result<Turn, Closed> {
        let port = &self.0.port;
        let local = port
            .turn
            .clone()
            .acquire_owned()
            .await
            .map_err(|_| Closed)?;
        let global = tokio::select! {
            biased;
            ()=self.cancelled()=>return Err(Closed),
            result=port.shared.turn.clone().acquire_owned()=>result.map_err(|_|Closed)?,
        };
        let resume = *lock(&port.shared.resume);
        if let Some(at) = resume
            && at > Instant::now()
        {
            tokio::select! {
                biased;
                ()=self.cancelled()=>return Err(Closed),
                ()=sleep_until(at)=>{}
            }
        }
        if self.closed() {
            return Err(Closed);
        }
        Ok(Turn {
            client: self.clone(),
            began: None,
            _global: global,
            _local: local,
        })
    }
}

/// Own both permits through the transaction, including when a blocking
/// store operation outlives the async task that submitted it.
#[must_use]
pub struct Turn {
    client: Client,
    began: Option<Instant>,
    _global: OwnedSemaphorePermit,
    _local: OwnedSemaphorePermit,
}

impl Turn {
    /// Start charging time only once the caller has the store.
    pub fn begin(&mut self) {
        self.begin_at(Instant::now());
    }
    /// Begin with what an earlier turn left of the time of a transaction.
    pub fn begin_for(&mut self, left: Duration) {
        let now = Instant::now();
        self.begin_at(now);
        lock(&self.client.0.state).until = Some(now + left);
    }
    fn begin_at(&mut self, now: Instant) {
        self.began = Some(now);
        lock(&self.client.0.state).until = Some(now + TRANSACTION);
    }
    pub fn spent(&self) -> bool {
        self.client.spent()
    }
}

fn resume_at(began: Option<Instant>, now: Instant) -> Option<Instant> {
    let took = now.duration_since(began?);
    (took > QUICK).then(|| now + took)
}

impl Drop for Turn {
    fn drop(&mut self) {
        // Record the deadline before releasing the global permit. The next
        // holder waits only the unelapsed part. No timer task is orphaned
        // if the runtime shuts down or a waiting client disconnects.
        *lock(&self.client.0.port.shared.resume) = resume_at(self.began, Instant::now());
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::{
        future::Future,
        pin::Pin,
        task::{Context, Waker},
    };

    fn pending<F: Future>(task: Pin<&mut F>) {
        let mut cx = Context::from_waker(Waker::noop());
        assert!(task.poll(&mut cx).is_pending());
    }

    #[test]
    fn admission_limits_and_identifiers_span_all_ports() {
        let budget = Budget::default();
        let a = budget.port();
        let b = budget.port();
        let mut clients = (0..50).map(|_| a.admit().unwrap()).collect::<Vec<_>>();
        assert!(b.admit().is_none());
        assert_eq!(budget.counts().accepted, 50);
        assert_eq!(budget.counts().unsigned, 50);
        let first = clients[0].clone();
        assert_eq!(first.number(), 1);
        first.sign_in();
        clients[0].sign_in();
        assert_eq!(budget.counts().unsigned, 49);
        clients.push(b.admit().unwrap());
        assert_eq!(clients[50].number(), 51);
        for c in &clients {
            c.sign_in();
        }
        while clients.len() < 200 {
            let c = b.admit().unwrap();
            c.sign_in();
            clients.push(c);
        }
        assert!(a.admit().is_none());
        assert_eq!(
            budget.counts(),
            Counts {
                clients: 200,
                accepted: 200,
                ..Counts::default()
            }
        );
        drop(clients);
        assert_eq!(budget.counts().clients, 1);
        drop(first);
        assert_eq!(
            budget.counts(),
            Counts {
                accepted: 200,
                ..Counts::default()
            }
        );
        let last = a.admit().unwrap();
        assert_eq!(last.number(), 201);
        drop(last);
        assert_eq!(budget.counts().unsigned, 0);
    }

    #[test]
    fn retained_bytes_are_replaced_only_on_success() {
        let budget = Budget::default();
        let a = budget.port().admit().unwrap();
        let b = budget.port().admit().unwrap();
        assert!(a.holds(FREE_HELD));
        assert_eq!(a.patience(), Duration::from_secs(3600));
        assert!(b.holds(MAX_HELD + FREE_HELD));
        assert!(!a.holds(FREE_HELD + 1));
        assert_eq!(a.patience(), IDLE);
        assert!(!b.holds(usize::MAX));
        assert_eq!(budget.counts().held, 128 << 20);
        assert!(b.holds(FREE_HELD + 1));
        assert_eq!(b.patience(), Duration::from_secs(300));
        assert!(a.holds(MAX_HELD + FREE_HELD - 1));
        assert!(!b.holds(FREE_HELD + 2));
        drop(a);
        assert_eq!(budget.counts().held, 1);
        assert!(b.holds(0));
        assert_eq!(b.patience(), IDLE);
        assert_eq!(budget.counts().held, 0);
        assert!(b.holds(MAX_HELD + FREE_HELD));
        drop(b);
        assert_eq!(budget.counts().held, 0);
    }

    #[test]
    fn initial_deadline_is_fixed_and_signed_deadlines_refresh() {
        let start = Instant::now();
        let c = Budget::default().port().admit().unwrap();
        assert!(!c.signed());
        assert!(c.sign_in_by() >= start + Duration::from_secs(10));
        assert_eq!(c.read_deadline(), c.sign_in_by());
        assert!(c.holds(FREE_HELD + 1));
        assert_eq!(c.read_deadline(), c.sign_in_by());
        c.sign_in();
        assert!(c.signed());
        let now = Instant::now();
        assert!(c.read_deadline() >= now + HELD_IDLE);
        assert!(c.read_deadline() <= Instant::now() + HELD_IDLE);
        assert!(c.write_deadline() >= now + Duration::from_secs(30));
        assert!(c.write_deadline() <= Instant::now() + Duration::from_secs(30));
        assert!(c.holds(0));
        assert!(c.read_deadline() >= now + IDLE);
    }

    #[tokio::test]
    async fn only_one_waiter_per_port_can_queue_for_the_engine() {
        let budget = Budget::default();
        let port = budget.port();
        let a = port.admit().unwrap();
        let b = port.admit().unwrap();
        let c = budget.port().admit().unwrap();
        let first = a.in_turn().await.unwrap();
        let mut same = Box::pin(b.in_turn());
        let mut other = Box::pin(c.in_turn());
        pending(same.as_mut());
        pending(other.as_mut());
        drop(first);
        pending(same.as_mut());
        let second = other.await.unwrap();
        pending(same.as_mut());
        drop(second);
        drop(same.await.unwrap());
    }

    #[tokio::test]
    async fn closing_interrupts_both_queues_and_the_active_transaction() {
        let budget = Budget::default();
        let port = budget.port();
        let a = port.admit().unwrap();
        let b = port.admit().unwrap();
        let another = budget.port();
        let c = another.admit().unwrap();
        let mut listener = Box::pin(port.cancelled());
        pending(listener.as_mut());
        let mut running = a.in_turn().await.unwrap();
        running.begin();
        let mut same = Box::pin(b.in_turn());
        let mut other = Box::pin(c.in_turn());
        pending(same.as_mut());
        pending(other.as_mut());
        another.close();
        assert!(matches!(other.await, Err(Closed)));
        port.close();
        port.close();
        listener.await;
        port.cancelled().await;
        assert!(running.spent());
        assert!(a.closed());
        assert!(matches!(same.await, Err(Closed)));
        assert!(matches!(a.in_turn().await, Err(Closed)));
        assert!(port.admit().is_none());
        drop(a);
        assert_eq!(budget.counts().clients, 3);
        drop(running);
        assert_eq!(budget.counts().clients, 2);
    }

    #[tokio::test]
    async fn dropping_waiters_returns_permits_and_keeps_cooldown() {
        let budget = Budget::default();
        let active = budget.port().admit().unwrap();
        let turn = active.in_turn().await.unwrap();
        let port = budget.port();
        let waiter = port.admit().unwrap();
        let mut queued = Box::pin(waiter.in_turn());
        pending(queued.as_mut());
        drop(queued);
        assert_eq!(port.0.turn.available_permits(), 1);
        drop(turn);
        let until = Instant::now() + Duration::from_secs(30);
        *lock(&budget.0.resume) = Some(until);
        let mut cooling = Box::pin(waiter.in_turn());
        pending(cooling.as_mut());
        port.close();
        assert!(matches!(cooling.await, Err(Closed)));
        assert_eq!(budget.0.turn.available_permits(), 1);
        assert_eq!(*lock(&budget.0.resume), Some(until));
        *lock(&budget.0.resume) = Some(Instant::now());
        drop(active.in_turn().await.unwrap());
    }

    #[tokio::test]
    async fn transaction_clock_begins_at_store_and_uses_strict_boundaries() {
        let budget = Budget::default();
        let c = budget.port().admit().unwrap();
        let mut turn = c.in_turn().await.unwrap();
        assert!(turn.spent());
        let now = Instant::now();
        turn.begin_at(now);
        assert!(!c.spent_at(now + Duration::from_secs(2)));
        assert!(c.spent_at(now + Duration::from_secs(2) + Duration::from_nanos(1)));
        assert_eq!(resume_at(None, now), None);
        assert_eq!(resume_at(Some(now), now + Duration::from_millis(50)), None);
        let slow = Duration::from_millis(51);
        assert_eq!(resume_at(Some(now), now + slow), Some(now + slow + slow));
        // What an earlier turn left is all that this one has.
        turn.begin_for(Duration::ZERO);
        assert!(c.spent_at(Instant::now() + Duration::from_nanos(1)));
        turn.begin_at(now - Duration::from_secs(1));
        drop(turn);
        assert!(lock(&budget.0.resume).is_some_and(|at| at >= now + Duration::from_secs(1)));
    }
}
