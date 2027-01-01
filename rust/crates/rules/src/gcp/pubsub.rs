//! Pull subscriptions of Pub/Sub: what a topic, a subscription and a message
//! may be, which messages a subscriber gets, and what follows a failed delivery.
use super::rest::{Refusal, invalid};
use alloc::{
    collections::{BTreeMap, BTreeSet},
    format,
    string::String,
    vec::Vec,
};
pub mod filter;

// Documented limits: https://docs.cloud.google.com/pubsub/quotas
pub const MOST_BYTES: i64 = 10_000_000;
pub const MOST_MESSAGES: usize = 1000;
const MOST_ATTRIBUTES: usize = 100;
const MOST_KEY: usize = 256;
const MOST_VALUE: usize = 1024;
const MOST_ORDERING: usize = 1024;

// Local bounds. Those of a topic keep one full topic from taking all the room.
pub const MOST_TOPICS: usize = 100;
pub const MOST_SUBSCRIPTIONS: usize = 100;
pub const MOST_ATTACHED: i64 = 20;
pub const MOST_SNAPSHOTS: usize = 50;
pub const TOPIC_ROOM: Room = Room {
    count: 2000,
    bytes: 16 << 20,
};
pub const PROJECT_ROOM: Room = Room {
    count: 10_000,
    bytes: 64 << 20,
};

const SECOND: i64 = 1_000_000_000;
const MILLI: i128 = 1_000_000;
const DAY: i64 = 86_400 * SECOND;
const RETENTION: core::ops::RangeInclusive<i64> = 600 * SECOND..=31 * DAY;
const DEFAULT_RETENTION: i64 = 7 * DAY;
const DEFAULT_EXPIRY: i64 = 31 * DAY;
const SNAPSHOT_LIFE: i64 = 7 * 86_400_000;
const SHORTEST_SNAPSHOT: i64 = 3_600_000;
const LONGEST_BACKOFF: i64 = 600 * SECOND;

type Check<T = ()> = Result<T, Refusal<'static>>;

fn exhausted(message: String) -> Refusal<'static> {
    Refusal {
        code: 429,
        status: "RESOURCE_EXHAUSTED",
        message,
        permission: None,
    }
}

fn precondition(message: String) -> Refusal<'static> {
    Refusal {
        code: 400,
        status: "FAILED_PRECONDITION",
        message,
        permission: None,
    }
}

pub fn valid_id(_: &str, id: &str) -> bool {
    (3..=255).contains(&id.len())
        && id.as_bytes()[0].is_ascii_alphabetic()
        && !id.starts_with("goog")
        && id
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"._~+%-".contains(&b))
}

/// The milliseconds of a time some nanoseconds before or after one in milliseconds.
pub fn shifted(millis: i64, nanos: i64) -> i64 {
    (i128::from(millis) * MILLI + i128::from(nanos)).div_euclid(MILLI) as i64
}

/// How long a topic or a subscription keeps messages, in nanoseconds.
pub fn retention(member: &str, given: Option<i64>) -> Check {
    match given {
        Some(nanos) if !RETENTION.contains(&nanos) => Err(invalid(format!(
            "{member} must be from 10 minutes to 31 days."
        ))),
        _ => Ok(()),
    }
}

/// The settings of a subscription that have a default or a limit. All times are
/// in nanoseconds.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Settings {
    pub ack_deadline: i64,
    pub exactly_once: bool,
    pub ordered: bool,
    pub retention: Option<i64>,
    /// None without a policy, Some(None) for one that never ends.
    pub expiry: Option<Option<i64>>,
    /// The most attempts of a dead-letter policy, 0 when it does not say.
    pub attempts: Option<i64>,
    /// The shortest and the longest wait of a retry policy.
    pub backoff: Option<(Option<i64>, Option<i64>)>,
}

impl Settings {
    /// The settings with what a member that was not given stands for.
    pub fn checked(mut self) -> Check<Self> {
        if self.ack_deadline == 0 {
            self.ack_deadline = if self.exactly_once { 60 } else { 10 };
        }
        if !(10..=600).contains(&self.ack_deadline) {
            return Err(invalid(
                "Subscription.ackDeadlineSeconds must be from 10 to 600.",
            ));
        }
        let kept = *self.retention.get_or_insert(DEFAULT_RETENTION);
        retention("Subscription.messageRetentionDuration", Some(kept))?;
        let expiry = *self.expiry.get_or_insert(Some(DEFAULT_EXPIRY));
        if expiry.is_some_and(|ttl| ttl < DAY || ttl < kept) {
            return Err(invalid(
                "Subscription.expirationPolicy.ttl must be at least one day and at least messageRetentionDuration.",
            ));
        }
        if let Some(attempts) = &mut self.attempts {
            if *attempts == 0 {
                *attempts = 5;
            }
            if !(5..=100).contains(attempts) {
                return Err(invalid(
                    "Subscription.deadLetterPolicy.maxDeliveryAttempts must be from 5 to 100.",
                ));
            }
        }
        if let Some((least, most)) = &mut self.backoff {
            let least = *least.get_or_insert(10 * SECOND);
            let most = *most.get_or_insert(LONGEST_BACKOFF);
            if most > LONGEST_BACKOFF || least > most {
                return Err(invalid(
                    "Subscription.retryPolicy: the backoffs must be from 0 to 600 seconds, and the minimum not longer than the maximum.",
                ));
            }
        }
        if self.exactly_once && self.ordered {
            return Err(invalid(
                "The simulator does not serve enableExactlyOnceDelivery together with enableMessageOrdering.",
            ));
        }
        Ok(self)
    }
}

/// The milliseconds to wait after so many failed deliveries. The shortest wait
/// doubles with each until the longest.
pub fn backoff((least, most): (i64, i64), failures: i64) -> i64 {
    let mut wait = least;
    for _ in 1..failures {
        wait = wait.saturating_mul(2);
        if wait >= most {
            break;
        }
    }
    wait.min(most) / 1_000_000
}

/// What the checks of a message look at.
pub struct Message<'a> {
    pub data: usize,
    pub attributes: &'a BTreeMap<String, String>,
    pub ordering: &'a str,
}

pub fn messages<'a>(given: impl ExactSizeIterator<Item = Message<'a>>) -> Check {
    if given.len() == 0 || given.len() > MOST_MESSAGES {
        return Err(invalid(format!(
            "A publish request must have from 1 to {MOST_MESSAGES} messages."
        )));
    }
    let mut total = 0;
    let mut first = None;
    for (i, m) in given.enumerate() {
        let attributes: usize = m.attributes.iter().map(|(k, v)| k.len() + v.len()).sum();
        total += (m.data + m.ordering.len() + attributes) as i64;
        if total > MOST_BYTES {
            return Err(invalid(format!(
                "The messages of a publish request are larger than {MOST_BYTES} bytes."
            )));
        }
        if m.data == 0 && m.attributes.is_empty() {
            return Err(invalid(format!(
                "Message {i} must have data or at least one attribute."
            )));
        }
        if m.attributes.len() > MOST_ATTRIBUTES {
            return Err(invalid(format!(
                "Message {i} has more than {MOST_ATTRIBUTES} attributes."
            )));
        }
        if m.ordering.len() > MOST_ORDERING {
            return Err(invalid(format!(
                "The ordering key of message {i} is longer than {MOST_ORDERING} bytes."
            )));
        }
        if *first.get_or_insert(m.ordering) != m.ordering {
            return Err(invalid(
                "All messages of a publish request must have the same ordering key.",
            ));
        }
        if m.attributes.iter().any(|(key, value)| {
            key.is_empty()
                || key.len() > MOST_KEY
                || value.len() > MOST_VALUE
                || key.starts_with("goog")
        }) {
            return Err(invalid(format!(
                "Message {i}: the key of an attribute has from 1 to {MOST_KEY} bytes and does not begin with goog, and its value has at most {MOST_VALUE} bytes."
            )));
        }
    }
    Ok(())
}

/// A number of messages and of their bytes.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Room {
    pub count: i64,
    pub bytes: i64,
}

/// Why messages are not stored, and the room that is left.
#[derive(Debug)]
pub struct Full {
    pub refusal: Refusal<'static>,
    left: Room,
}

impl Full {
    /// How many of the messages fit, from the first one on.
    pub fn fitting(&self, sizes: impl Iterator<Item = i64>) -> usize {
        let mut bytes = 0;
        sizes
            .enumerate()
            .take_while(|(i, size)| {
                bytes += size;
                (*i as i64) < self.left.count && bytes <= self.left.bytes
            })
            .count()
    }
}

/// Whether more messages fit beside those that are held. name says whose limit it is.
pub fn room(name: &str, limit: Room, held: Room, more: Room) -> Result<(), Full> {
    let left = Room {
        count: limit.count - held.count,
        bytes: limit.bytes - held.bytes,
    };
    if more.count <= left.count && more.bytes <= left.bytes {
        return Ok(());
    }
    Err(Full {
        refusal: exhausted(format!(
            "The {name} would hold more than {} messages or {} bytes, a limit of the simulator. Acknowledge or purge messages, or delete an unused subscription or snapshot.",
            limit.count, limit.bytes
        )),
        left,
    })
}

/// Refuses one resource more than most.
pub fn another(table: &str, stored: usize, most: usize) -> Check {
    if stored < most {
        return Ok(());
    }
    Err(exhausted(format!(
        "The project already has {stored} {table}, the most that the simulator holds."
    )))
}

pub fn attach(attached: i64) -> Check {
    if attached < MOST_ATTACHED {
        return Ok(());
    }
    Err(exhausted(format!(
        "The topic already has {attached} attached subscriptions, the most in the simulator."
    )))
}

/// Refuses a detached subscription, which has no backlog.
pub fn attached(id: &str, detached: bool) -> Check {
    if !detached {
        return Ok(());
    }
    Err(precondition(format!(
        "The subscription is detached from its topic (resource={id})."
    )))
}

/// When a snapshot ends whose oldest message has this time of publication.
pub fn snapshot_end(now: i64, oldest: Option<i64>) -> Check<i64> {
    let end = oldest.unwrap_or(now) + SNAPSHOT_LIFE;
    if end < now + SHORTEST_SNAPSHOT {
        return Err(precondition(
            "The oldest unacknowledged message of the subscription is too old: the snapshot would expire in less than an hour.".into(),
        ));
    }
    Ok(end)
}

/// A message that a subscription still has to deliver.
pub struct Delivery<'a> {
    pub seq: i64,
    pub ready: bool,
    pub due: i64,
    pub published: i64,
    pub bytes: i64,
    pub ordering: &'a str,
}

/// Chooses what goes out now of deliveries in the order of publication. Under a
/// key of an ordered subscription a message waits until all before it are
/// acknowledged or go out with it.
pub struct Choice {
    pub ordered: bool,
    pub now: i64,
    /// What was published before this is no longer retained.
    pub horizon: i64,
    pub most: usize,
    pub chosen: Vec<i64>,
    /// When the next wait after a failure ends.
    pub soon: Option<i64>,
    bytes: i64,
    blocked: BTreeSet<String>,
}

impl Choice {
    pub fn new(ordered: bool, now: i64, horizon: i64, most: usize) -> Self {
        Self {
            ordered,
            now,
            horizon,
            most,
            chosen: Default::default(),
            soon: None,
            bytes: 0,
            blocked: BTreeSet::new(),
        }
    }

    /// Looks at the next delivery. It says false when nothing more fits.
    pub fn take(&mut self, d: &Delivery<'_>) -> bool {
        if d.published < self.horizon {
            return true;
        }
        let ordered = self.ordered && !d.ordering.is_empty();
        let waits = d.due > self.now;
        if !d.ready || waits || ordered && self.blocked.contains(d.ordering) {
            if d.ready && waits {
                self.soon = Some(self.soon.map_or(d.due, |at| at.min(d.due)));
            }
            if ordered {
                self.blocked.insert(d.ordering.into());
            }
            return true;
        }
        self.bytes += d.bytes;
        if self.bytes > MOST_BYTES && !self.chosen.is_empty() {
            return false;
        }
        self.chosen.push(d.seq);
        self.chosen.len() < self.most
    }
}

/// Which acknowledgments of an ordered subscription count now: those that waited
/// for earlier messages of their key, and do so no more. The deliveries come in
/// the order of publication, each with whether its acknowledgment waits.
pub fn released<'a>(deliveries: impl Iterator<Item = (i64, bool, &'a str)>) -> Vec<i64> {
    let mut waits = BTreeSet::new();
    let mut ready = Vec::new();
    for (seq, held, key) in deliveries {
        if held && !waits.contains(key) {
            ready.push(seq);
        } else if !key.is_empty() {
            waits.insert(key);
        }
    }
    ready
}

#[cfg(test)]
mod tests {
    use super::*;
    use alloc::vec;

    #[test]
    fn a_key_holds_back_what_follows_its_first_outstanding_message() {
        let give = |seq, ready, due, ordering| Delivery {
            seq,
            ready,
            due,
            published: 100,
            bytes: 4_000_000,
            ordering,
        };
        let all = [
            give(1, false, 200, "a"),
            give(2, true, 0, "a"),
            give(3, true, 0, "b"),
            give(4, true, 170, ""),
            give(5, true, 0, "b"),
            give(6, true, 0, ""),
        ];
        let choose = |ordered, horizon, most| {
            let mut choice = Choice::new(ordered, 150, horizon, most);
            let _ = all.iter().all(|d| choice.take(d));
            (choice.chosen, choice.soon)
        };
        assert_eq!(choose(true, 0, 9), (vec![3, 5], Some(170)));
        assert_eq!(choose(false, 0, 1), (vec![2], None));
        assert_eq!(choose(false, 0, 9), (vec![2, 3], Some(170)));
        assert_eq!(choose(true, 101, 9), (vec![], None));
        let held = [
            (1, true, "a"),
            (2, false, "a"),
            (3, true, "a"),
            (4, true, "b"),
        ];
        assert_eq!(released(held.into_iter()), [1, 4]);
    }

    #[test]
    fn the_wait_after_a_failure_doubles_up_to_its_limit() {
        let policy = (250 * 1_000_000, SECOND);
        let waits = [1, 2, 3, 4, 90].map(|n| backoff(policy, n));
        assert_eq!(waits, [250, 500, 1000, 1000, 1000]);
        assert_eq!(backoff((0, SECOND), 9), 0);
        assert_eq!(shifted(10, -1), 9);
    }

    #[test]
    fn only_the_first_messages_that_fit_are_taken() {
        let limit = Room {
            count: 3,
            bytes: 10,
        };
        let held = Room { count: 1, bytes: 2 };
        let more = Room { count: 3, bytes: 6 };
        let full = room("topic t", limit, held, more).unwrap_err();
        assert_eq!(full.fitting([2, 2, 2].into_iter()), 2);
        assert_eq!(full.fitting([6, 3, 1].into_iter()), 1);
        assert!(room("topic t", limit, held, Room { count: 2, bytes: 8 }).is_ok());
    }
}
