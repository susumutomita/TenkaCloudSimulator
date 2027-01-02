//! The requests whose stacks still wait. The queue can deliver a message again, but its
//! work runs once.
use crate::clock::{Ctx, TICK};
use sha2::{Digest, Sha256};
use std::{
    collections::BTreeMap,
    sync::{Arc, Condvar, Mutex, MutexGuard, PoisonError},
};
use time::OffsetDateTime;
use tokio::sync::watch;

const MOST: usize = 1024; // requests whose answers are kept

pub type Id = [u8; 32];

pub fn id(message: &[u8]) -> Id {
    Sha256::digest(message).into()
}

#[derive(Default)]
struct End {
    done: bool,
    /// None if the simulator stopped before there was an answer.
    answer: Option<Vec<u8>>,
}

/// The work for one request.
pub struct Work {
    pub sent: OffsetDateTime,
    pub expiry: OffsetDateTime,
    stop: watch::Sender<bool>,
    end: Mutex<End>,
    ended: Condvar,
}

impl Work {
    pub fn new(sent: OffsetDateTime, expiry: OffsetDateTime) -> Self {
        Self {
            sent,
            expiry,
            stop: watch::Sender::new(false),
            end: Mutex::default(),
            ended: Condvar::new(),
        }
    }

    pub fn stop(&self) {
        self.stop.send_replace(true);
    }

    pub fn stopped(&self) -> watch::Receiver<bool> {
        self.stop.subscribe()
    }

    fn end(&self) -> MutexGuard<'_, End> {
        self.end.lock().unwrap_or_else(PoisonError::into_inner)
    }

    fn finish(&self, answer: Option<Vec<u8>>) {
        *self.end() = End { done: true, answer };
        self.ended.notify_all();
    }

    /// Waits for the end of the work and returns its answer. It fails if `ctx` ends
    /// before.
    pub fn answer(&self, ctx: &Ctx) -> Result<Option<Vec<u8>>, crate::clock::Ended> {
        let mut end = self.end();
        loop {
            if end.done {
                return Ok(end.answer.clone());
            }
            ctx.check()?;
            end = self
                .ended
                .wait_timeout(end, ctx.left().min(TICK))
                .unwrap_or_else(PoisonError::into_inner)
                .0;
        }
    }
}

struct Known {
    work: Arc<Work>,
    answered: bool,
    /// The queue does not hold the message any more.
    deleted: bool,
}

#[derive(Default)]
pub struct Requests {
    known: BTreeMap<Id, Known>,
    /// By resource, in the order of arrival.
    active: BTreeMap<String, Vec<Arc<Work>>>,
}

pub enum Entry {
    /// Another delivery of the same message.
    Again(Arc<Work>),
    /// There is no room for another answer.
    Full,
    /// The earlier requests of the same resource that still run.
    New(Vec<Arc<Work>>),
}

impl Requests {
    pub fn enter(
        &mut self,
        id: Id,
        resource: &str,
        work: &Arc<Work>,
        now: OffsetDateTime,
    ) -> Entry {
        if let Some(known) = self.known.get(&id) {
            return Entry::Again(known.work.clone());
        }
        if !self.keep(id, work, now) {
            return Entry::Full;
        }
        let active = self.active.entry(resource.to_owned()).or_default();
        let before = active.clone();
        active.push(work.clone());
        Entry::New(before)
    }

    /// Remembers a request and reports whether there is room for it. It forgets the
    /// requests whose stacks no longer wait. If there are still too many, it forgets
    /// the one with the least time left whose message is deleted. The queue can deliver
    /// any other message again.
    fn keep(&mut self, id: Id, work: &Arc<Work>, now: OffsetDateTime) -> bool {
        self.known
            .retain(|_, known| !known.answered || now <= known.work.expiry);
        if self.known.len() >= MOST {
            let oldest = self
                .known
                .iter()
                .filter(|(_, known)| known.deleted)
                .min_by_key(|(_, known)| known.work.expiry)
                .map(|(id, _)| *id);
            let Some(oldest) = oldest else {
                return false;
            };
            self.known.remove(&oldest);
        }
        self.known.insert(
            id,
            Known {
                work: work.clone(),
                answered: false,
                deleted: false,
            },
        );
        true
    }

    /// Without an answer, the next process does the work again.
    pub fn leave(&mut self, id: Id, resource: &str, work: &Arc<Work>, answer: Option<Vec<u8>>) {
        match self.known.get_mut(&id) {
            Some(known) if answer.is_some() => known.answered = true,
            _ => {
                self.known.remove(&id);
            }
        }
        if let Some(active) = self.active.get_mut(resource) {
            active.retain(|other| !Arc::ptr_eq(other, work));
            if active.is_empty() {
                self.active.remove(resource);
            }
        }
        work.finish(answer);
    }

    pub fn deleted(&mut self, id: Id, deleted: bool) {
        if let Some(known) = self.known.get_mut(&id) {
            known.deleted = deleted;
        }
    }
}

#[test]
fn a_full_store_forgets_only_what_cannot_come_again() {
    let now = OffsetDateTime::UNIX_EPOCH;
    let work = |seconds| {
        let end = now + std::time::Duration::from_secs(seconds);
        Arc::new(Work::new(now, end))
    };
    let mut requests = Requests::default();
    let mut all = Vec::new();
    for i in 0..MOST {
        let (id, work) = (id(&i.to_be_bytes()), work(100 + i as u64));
        let resource = i.to_string();
        assert!(matches!(
            requests.enter(id, &resource, &work, now),
            Entry::New(before) if before.is_empty()
        ));
        requests.leave(id, &resource, &work, Some(Vec::new()));
        all.push((id, work));
    }
    let (next, more) = (id(b"next"), work(500));
    assert!(matches!(requests.enter(next, "r", &more, now), Entry::Full));
    requests.deleted(all[7].0, true);
    requests.deleted(all[3].0, true);
    assert!(matches!(
        requests.enter(next, "r", &more, now),
        Entry::New(_)
    ));
    assert!(!requests.known.contains_key(&all[3].0) && requests.known.contains_key(&all[7].0));
    assert!(matches!(
        requests.enter(next, "r", &more, now),
        Entry::Again(_)
    ));
    // The stack of none of the old ones waits any more.
    let late = now + std::time::Duration::from_secs(5000);
    let last = work(9000);
    let Entry::New(before) = requests.enter(id(b"last"), "r", &last, late) else {
        panic!("no room");
    };
    assert!(Arc::ptr_eq(&before[0], &more) && requests.known.len() == 2);
}
