//! What a trigger of Eventarc Standard may watch and where it may deliver, and
//! when a delivery is tried again. The caller reads the facts about workflows,
//! buckets and triggers in the transaction that uses the decision.
use super::rest::{Refusal, invalid, quoted};
use alloc::{format, string::String};

pub const MOST_TRIGGERS: i64 = 50;
/// How many deliveries wait, of all triggers. The SQL triggers of the objects
/// hold the same number.
pub const MOST_DELIVERIES: i64 = 1000;
pub const PROVIDER: &str = "storage.googleapis.com";

/// The types of the events that the service delivers, and what they say.
pub const TYPES: [(&str, &str); 3] = [
    (
        "google.cloud.storage.object.v1.finalized",
        "An object, or a new generation of one, was created in the bucket.",
    ),
    (
        "google.cloud.storage.object.v1.deleted",
        "An object was deleted or replaced.",
    ),
    (
        "google.cloud.storage.object.v1.metadataUpdated",
        "The metadata of an object changed.",
    ),
];

fn region_char(c: u8) -> bool {
    c.is_ascii_lowercase() || c.is_ascii_digit() || c == b'-'
}

/// The form of the ID of a trigger. One of a function has the ID of the
/// function and seven characters, so only a request has a lower limit.
pub fn is_trigger_id(id: &str, most: usize) -> bool {
    id.len() <= most
        && id.as_bytes().first().is_some_and(u8::is_ascii_lowercase)
        && !id.ends_with('-')
        && id.bytes().all(region_char)
}

pub fn new_id(id: &str) -> Result<(), Refusal<'static>> {
    if is_trigger_id(id, 63) {
        return Ok(());
    }
    Err(invalid(
        "triggerId must have 1 to 63 lowercase letters, digits and hyphens. It begins with a letter and does not end with a hyphen.",
    ))
}

#[derive(Clone, Copy)]
pub struct Filter<'a> {
    pub attribute: &'a str,
    pub value: &'a str,
    pub operator: &'a str,
}

/// What the filters of a trigger select.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Watched<'a> {
    pub kind: &'a str,
    pub bucket: &'a str,
}

fn check_type(name: &str) -> Result<(), Refusal<'static>> {
    if TYPES.iter().any(|(known, _)| *known == name) {
        return Ok(());
    }
    Err(invalid(match name {
        "google.cloud.storage.object.v1.archived" => format!(
            "The buckets of the simulator keep no older versions of an object, so there are no events of the type {name}."
        ),
        "google.cloud.pubsub.topic.v1.messagePublished" | "google.cloud.audit.log.v1.written" => {
            format!(
                "The simulator does not deliver events of the type {name}. It has the ones of Cloud Storage."
            )
        }
        _ => format!(
            "There is no event type {} in the simulator. providers.list has the ones that it delivers.",
            quoted(name, 100)
        ),
    }))
}

/// Refuses what no event of the simulator can match.
pub fn watched<'a>(
    filters: impl IntoIterator<Item = Filter<'a>>,
) -> Result<Watched<'a>, Refusal<'static>> {
    let (mut kind, mut bucket) = ("", "");
    for filter in filters {
        if !filter.operator.is_empty() {
            return Err(invalid(
                "The events of Cloud Storage are filtered by exact values, so a filter has no operator.",
            ));
        }
        let to = match filter.attribute {
            "type" => &mut kind,
            "bucket" => &mut bucket,
            other => {
                return Err(invalid(format!(
                    "There is no filter for the attribute {}. The events of Cloud Storage have type and bucket.",
                    quoted(other, 64)
                )));
            }
        };
        if !to.is_empty() || filter.value.is_empty() {
            return Err(invalid(format!(
                "The filter for {} needs one value.",
                filter.attribute
            )));
        }
        *to = filter.value;
    }
    if kind.is_empty() {
        return Err(invalid("A trigger needs a filter for the attribute type."));
    }
    check_type(kind)?;
    if bucket.is_empty() {
        return Err(invalid(
            "The events of Cloud Storage need a filter for the attribute bucket.",
        ));
    }
    Ok(Watched { kind, bucket })
}

/// What a request says about the deliveries of a trigger.
#[derive(Clone, Copy, Default)]
pub struct Delivery<'a> {
    pub content_type: &'a str,
    pub has_retry_policy: bool,
    pub cloud_function: &'a str,
    pub workflow: &'a str,
}

/// The location and the ID of the workflow that gets the events.
pub fn workflow<'a>(
    project: &str,
    delivery: Delivery<'a>,
) -> Result<(&'a str, &'a str), Refusal<'static>> {
    if !matches!(delivery.content_type, "" | "application/json") {
        return Err(invalid(
            "The simulator writes events only as application/json, so eventDataContentType can only be that.",
        ));
    }
    if delivery.has_retry_policy {
        return Err(invalid(
            "A retryPolicy can be set only for Cloud Run destinations, which the simulator does not have. A function has one in its eventTrigger.",
        ));
    }
    if !delivery.cloud_function.is_empty() {
        return Err(invalid(
            "destination.cloudFunction is set by the service. Give the function an eventTrigger with the Cloud Functions API.",
        ));
    }
    delivery
        .workflow
        .strip_prefix("projects/")
        .and_then(|rest| rest.strip_prefix(project))
        .and_then(|rest| rest.strip_prefix("/locations/"))
        .and_then(|rest| rest.split_once("/workflows/"))
        .filter(|(location, id)| {
            (1..=63).contains(&location.len())
                && location.bytes().all(region_char)
                && (1..=64).contains(&id.len())
                && id
                    .bytes()
                    .all(|c| c.is_ascii_alphanumeric() || matches!(c, b'_' | b'-'))
        })
        .ok_or_else(|| {
            invalid(format!(
                "destination.workflow must be projects/{project}/locations/LOCATION/workflows/WORKFLOW."
            ))
        })
}

/// A trigger keeps the type of its events.
pub fn same_type(before: &str, after: &str) -> Result<(), Refusal<'static>> {
    if before == after {
        return Ok(());
    }
    Err(invalid(format!(
        "The type of a trigger cannot change. Create another trigger for {after}."
    )))
}

/// Refuses a bucket from which the trigger could receive nothing. at is where
/// the bucket is, None when the project does not have it.
pub fn bucket(name: &str, at: Option<&str>, location: &str) -> Result<(), Refusal<'static>> {
    let name = quoted(name, 100);
    let Some(at) = at.map(str::to_lowercase) else {
        return Err(invalid(format!(
            "The bucket {name} does not exist in the project."
        )));
    };
    if at == location {
        return Ok(());
    }
    Err(invalid(format!(
        "The bucket {name} is in {at} and the trigger in {location}. A trigger is in the location of its bucket."
    )))
}

/// Where the trigger of a function can be.
pub fn region(location: &str, all: &[&str]) -> Result<(), Refusal<'static>> {
    if all.contains(&location) {
        return Ok(());
    }
    Err(invalid(format!(
        "There is no trigger region {}. The simulator has {}.",
        quoted(location, 64),
        all.join(", ")
    )))
}

/// A request cannot change the trigger of a function, whose name is given.
pub fn own(function: &str) -> Result<(), Refusal<'static>> {
    if function.is_empty() {
        return Ok(());
    }
    Err(Refusal {
        status: "FAILED_PRECONDITION",
        ..invalid(format!(
            "The trigger belongs to {function}. Change the eventTrigger of the function."
        ))
    })
}

const SECOND: i128 = 1_000_000_000;
// Both delays and the time that an event is kept are the ones of Eventarc.
const FIRST_DELAY: i128 = 10 * SECOND;
const LAST_DELAY: i128 = 600 * SECOND;
const KEPT: i128 = 24 * 3600 * SECOND;
/// A function that did not get its turn was not called.
const BUSY_DELAY: i128 = 5 * SECOND;

/// An attempt to deliver an event. Its times are nanoseconds since 1970.
#[derive(Clone, Copy)]
pub struct Attempt {
    /// With this one.
    pub number: i64,
    /// Whether a failed delivery is not repeated.
    pub once: bool,
    pub made: i128,
}

impl Attempt {
    /// Whether nobody gets the event any more. It may have waited while the
    /// simulator was off.
    pub fn is_late(&self, now: i128) -> bool {
        now > self.made + KEPT
    }

    /// Whether a stop during the only attempt used it up. The attempt was
    /// counted before the call, so that a crash does not make it an endless one.
    pub fn is_spent(&self) -> bool {
        self.once && self.number != 1
    }

    /// What happens after a failure.
    pub fn failed(&self, now: i128) -> Failed {
        if self.once {
            return Failed::Lost("was not delivered");
        }
        // The seventh doubling is over the last delay.
        let delay = match self.number {
            1..=6 => FIRST_DELAY << (self.number - 1),
            _ => LAST_DELAY,
        };
        let next = now + delay;
        if next > self.made + KEPT {
            Failed::Lost("was not delivered in 24 hours")
        } else {
            Failed::Again(next)
        }
    }
}

#[derive(Debug, PartialEq, Eq)]
pub enum Failed {
    Again(i128),
    Lost(&'static str),
}

/// When an event is offered again that a function had no time for.
pub fn after_busy(now: i128) -> i128 {
    now + BUSY_DELAY
}

/// What a trigger reports about the events that found no room.
pub fn lost(dropped: i64) -> Option<String> {
    (dropped > 0).then(|| {
        format!(
            "{dropped} events were lost because {MOST_DELIVERIES} deliveries waited, as many as the simulator keeps."
        )
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use alloc::vec::Vec;

    const FINALIZED: &str = TYPES[0].0;

    fn filter<'a>(attribute: &'a str, value: &'a str) -> Filter<'a> {
        Filter {
            attribute,
            value,
            operator: "",
        }
    }

    #[test]
    fn a_trigger_watches_one_type_in_one_bucket_of_its_location() {
        let (kind, uploads) = (filter("type", FINALIZED), filter("bucket", "uploads"));
        let found = watched([uploads, kind]).unwrap();
        assert_eq!((found.kind, found.bucket), (FINALIZED, "uploads"));
        let operator = Filter {
            operator: "match-path-pattern",
            ..uploads
        };
        for (filters, reason) in [
            (&[uploads][..], "filter for the attribute type"),
            (&[kind][..], "filter for the attribute bucket"),
            (&[kind, uploads, uploads][..], "bucket needs one value"),
            (&[kind, filter("name\u{200b}", "x")][..], "\"name\\u200b\""),
            (&[kind, operator][..], "has no operator"),
            (
                &[filter("type", "finalize")][..],
                "no event type \"finalize\"",
            ),
        ] {
            let refused = watched(filters.iter().copied()).unwrap_err();
            assert!(refused.message.contains(reason), "{}", refused.message);
        }
        assert!(bucket("uploads", Some("US"), "us").is_ok());
        for (at, reason) in [
            (None, "does not exist"),
            (Some("US-EAST1"), "is in us-east1"),
        ] {
            let refused = bucket("uploads", at, "us").unwrap_err();
            assert!(refused.message.contains(reason), "{}", refused.message);
        }
        assert!(is_trigger_id("made", 63) && !is_trigger_id("made-", 63));
        assert!(!is_trigger_id("Upper", 63) && !is_trigger_id("", 63));
    }

    #[test]
    fn only_a_workflow_of_the_project_gets_the_events() {
        let delivery = Delivery {
            workflow: "projects/shop/locations/us-central1/workflows/greet",
            ..Default::default()
        };
        assert_eq!(
            workflow("shop", delivery).unwrap(),
            ("us-central1", "greet")
        );
        for wrong in [
            Delivery::default(),
            Delivery {
                workflow: "projects/shop/locations/us-central1/workflows/a/workflows/b",
                ..delivery
            },
            Delivery {
                content_type: "application/protobuf",
                ..delivery
            },
            Delivery {
                has_retry_policy: true,
                ..delivery
            },
            Delivery {
                cloud_function: "f",
                ..delivery
            },
        ] {
            assert!(workflow("shop", wrong).is_err());
        }
        assert!(workflow("sho", delivery).is_err());
    }

    #[test]
    fn a_failed_delivery_is_repeated_for_a_day() {
        let mut attempt = Attempt {
            number: 1,
            once: false,
            made: 0,
        };
        let (mut now, mut delays) = (0, Vec::new());
        while let Failed::Again(next) = attempt.failed(now) {
            delays.push((next - now) / SECOND);
            now = next;
            attempt.number += 1;
        }
        assert_eq!(delays[..8], [10, 20, 40, 80, 160, 320, 600, 600]);
        assert!(now <= KEPT && now + LAST_DELAY > KEPT);
        assert!(!attempt.is_late(KEPT) && attempt.is_late(KEPT + 1));
        attempt.once = true;
        assert_eq!(attempt.failed(0), Failed::Lost("was not delivered"));
        assert!(attempt.is_spent());
    }
}
