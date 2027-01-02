//! Which environment serves an event, and when one ends. Nothing here starts, ends or
//! waits for anything.
use std::{sync::Arc, time::Duration};
use tokio::time::Instant;

const PER_FUNCTION: usize = 2;
const IN_ALL: usize = 8;
const IDLE: Duration = Duration::from_secs(600);
pub const AGE: Duration = Duration::from_secs(3600);

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Phase {
    Starting,
    /// For an event.
    Waiting,
    Busy,
    Closing,
}

/// What the pool has to know about an environment itself.
pub trait Tenant {
    /// It can serve no more events.
    fn failed(&self) -> bool;
}

pub struct Seat<E> {
    pub id: u64,
    pub own: Arc<E>,
    /// The function, and the version of it.
    pub arn: String,
    pub key: String,
    /// When the emulator described this version.
    pub read: Instant,
    pub phase: Phase,
    /// The events that wait for this one.
    pub waiters: usize,
    pub created: Instant,
    pub used: Instant,
    pub digest: String,
}

/// The function for which an event needs an environment.
#[derive(Clone, Copy)]
pub struct Want<'a> {
    pub arn: &'a str,
    pub key: &'a str,
    pub read: Instant,
}

/// Whether one more environment may start.
#[derive(Debug, PartialEq, Eq)]
pub enum Room {
    Free,
    /// Once this one has ended.
    After(u64),
    Full,
}

pub struct Pool<E> {
    last: u64,
    pub seats: Vec<Seat<E>>,
}

impl<E> Default for Pool<E> {
    fn default() -> Self {
        Self {
            last: 0,
            seats: Vec::new(),
        }
    }
}

impl<E: Tenant> Pool<E> {
    pub fn add(&mut self, own: Arc<E>, want: Want<'_>, now: Instant) -> u64 {
        self.last += 1;
        self.seats.push(Seat {
            id: self.last,
            own,
            arn: want.arn.into(),
            key: want.key.into(),
            read: want.read,
            phase: Phase::Starting,
            waiters: 0,
            created: now,
            used: now,
            digest: String::new(),
        });
        self.last
    }

    pub fn seat(&mut self, id: u64) -> Option<&mut Seat<E>> {
        self.seats.iter_mut().find(|seat| seat.id == id)
    }

    pub fn remove(&mut self, id: u64) {
        self.seats.retain(|seat| seat.id != id);
    }

    /// Takes an environment that waits for an event of this function, and names the
    /// ones that nobody may use any more. `awaited` is the one for which the event
    /// waits. One for which another event waits is not free.
    pub fn take(
        &mut self,
        want: Want<'_>,
        awaited: Option<u64>,
        now: Instant,
    ) -> (Option<u64>, Vec<u64>) {
        let mut old = Vec::new();
        for seat in &mut self.seats {
            let free = seat.waiters == 0 || Some(seat.id) == awaited;
            if seat.phase != Phase::Waiting || seat.arn != want.arn || !free {
                continue;
            }
            // An event from before an update can use the new version.
            let outdated = seat.key != want.key && seat.read <= want.read;
            if outdated || now.duration_since(seat.created) > AGE || seat.own.failed() {
                old.push(seat.id);
                continue;
            }
            seat.phase = Phase::Busy;
            return (Some(seat.id), old);
        }
        (None, old)
    }

    pub fn starts(&self, id: u64) -> bool {
        self.seats
            .iter()
            .any(|seat| seat.id == id && seat.phase == Phase::Starting)
    }

    /// An environment whose event ran out of time.
    pub fn abandoned(&self, key: &str) -> Option<u64> {
        let left =
            |seat: &&Seat<E>| seat.phase == Phase::Starting && seat.key == key && seat.waiters == 0;
        self.seats.iter().find(left).map(|seat| seat.id)
    }

    /// If there are too many, the one that was idle for the longest time makes the
    /// room, but not one for which an event waits. One that is ending already makes it.
    pub fn room(&self, arn: &str) -> Room {
        if self.seats.iter().filter(|seat| seat.arn == arn).count() >= PER_FUNCTION {
            return Room::Full;
        }
        if self.seats.len() < IN_ALL {
            return Room::Free;
        }
        let ending = self.seats.iter().any(|seat| seat.phase == Phase::Closing);
        let idle = |seat: &&Seat<E>| seat.phase == Phase::Waiting && seat.waiters == 0;
        let oldest = self.seats.iter().filter(idle).min_by_key(|seat| seat.used);
        match oldest {
            Some(seat) if !ending => Room::After(seat.id),
            _ => Room::Full,
        }
    }

    /// The environments that nobody used for some time.
    pub fn unused(&self, now: Instant) -> Vec<u64> {
        let over = |seat: &&Seat<E>| {
            seat.phase == Phase::Waiting
                && (now.duration_since(seat.used) > IDLE
                    || now.duration_since(seat.created) > AGE
                    || seat.own.failed())
        };
        self.seats.iter().filter(over).map(|seat| seat.id).collect()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    struct Ship(bool);
    impl Tenant for Ship {
        fn failed(&self) -> bool {
            self.0
        }
    }

    fn want<'a>(arn: &'a str, key: &'a str, read: Instant) -> Want<'a> {
        Want { arn, key, read }
    }

    #[test]
    fn an_event_takes_only_an_environment_that_is_free_for_it() {
        let now = Instant::now();
        let later = now + Duration::from_secs(1);
        let mut pool = Pool::default();
        let first = pool.add(Arc::new(Ship(false)), want("tide", "one", now), now);
        assert_eq!(
            pool.take(want("tide", "one", now), None, now),
            (None, vec![])
        );
        assert_eq!(pool.abandoned("one"), Some(first));
        let seat = pool.seat(first).unwrap();
        (seat.phase, seat.waiters) = (Phase::Waiting, 1);
        for key in ["one", "two"] {
            assert_eq!(
                pool.take(want("tide", key, later), None, now),
                (None, vec![])
            );
        }
        assert_eq!(
            pool.take(want("tide", "one", now), Some(first), now),
            (Some(first), vec![])
        );
        let seat = pool.seat(first).unwrap();
        (seat.phase, seat.waiters, seat.read) = (Phase::Waiting, 0, later);
        // The description of this event is older than the environment.
        assert_eq!(
            pool.take(want("tide", "zero", now), None, now),
            (Some(first), vec![])
        );
        pool.seat(first).unwrap().phase = Phase::Waiting;
        assert_eq!(
            pool.take(want("tide", "two", later), None, now),
            (None, vec![first])
        );
        let old = now + AGE + Duration::from_secs(1);
        assert_eq!(
            pool.take(want("tide", "one", now), None, old),
            (None, vec![first])
        );
        assert!(pool.unused(now + IDLE).is_empty());
        assert_eq!(pool.unused(later + IDLE), vec![first]);
        pool.seat(first).unwrap().own = Arc::new(Ship(true));
        assert_eq!(pool.unused(now), vec![first]);
    }

    #[test]
    fn the_longest_idle_environment_makes_room() {
        let now = Instant::now();
        let mut pool = Pool::default();
        let names: Vec<_> = (0..IN_ALL).map(|n| format!("f{}", n / 2)).collect();
        for (n, name) in names.iter().enumerate() {
            assert_eq!(pool.room(name), Room::Free);
            let id = pool.add(Arc::new(Ship(false)), want(name, "", now), now);
            let seat = pool.seat(id).unwrap();
            seat.used = now - Duration::from_secs(n as u64);
            seat.phase = Phase::Waiting;
        }
        assert_eq!(pool.room("f0"), Room::Full);
        assert_eq!(pool.room("new"), Room::After(8));
        pool.seat(8).unwrap().waiters = 1;
        assert_eq!(pool.room("new"), Room::After(7));
        pool.seat(1).unwrap().phase = Phase::Closing;
        assert_eq!(pool.room("new"), Room::Full);
        pool.remove(1);
        assert_eq!(pool.room("new"), Room::Free);
    }
}
