//! Eventarc Standard trigger decisions. The adapter supplies the merged patch
//! and reads workflow, bucket and project facts in the mutation transaction.
use alloc::{format, string::String};

pub const PROVIDER: &str = "storage.googleapis.com";

/// The types of the events in the catalog, and what they say.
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

#[derive(Clone, Copy)]
pub struct Filter<'a> {
    pub attribute: &'a str,
    pub value: &'a str,
    pub operator: &'a str,
}

#[derive(Clone, Copy)]
pub struct Config<'a> {
    pub filters: &'a [Filter<'a>],
    pub content_type: &'a str,
    pub retry_policy_present: bool,
    pub cloud_function: &'a str,
    pub workflow: &'a str,
}

#[derive(Debug, PartialEq, Eq)]
pub enum Error {
    Invalid(String),
    AlreadyExists,
    Exhausted,
    FunctionOwned,
    StaleEtag,
}

fn invalid(message: &str) -> Error {
    Error::Invalid(message.into())
}

pub fn valid_trigger_id(id: &str, creating: bool) -> bool {
    // Function-owned triggers have a seven-byte suffix on lookup.
    id.len() <= (if creating { 63 } else { 70 })
        && id.as_bytes().first().is_some_and(u8::is_ascii_lowercase)
        && !id.ends_with('-')
        && id.bytes().all(region_char)
}

fn region_char(c: u8) -> bool {
    c.is_ascii_lowercase() || c.is_ascii_digit() || c == b'-'
}

fn check_type(name: &str) -> Result<(), Error> {
    match name {
        "google.cloud.storage.object.v1.finalized"
        | "google.cloud.storage.object.v1.deleted"
        | "google.cloud.storage.object.v1.metadataUpdated" => Ok(()),
        "google.cloud.storage.object.v1.archived" => Err(Error::Invalid(format!(
            "The buckets of the simulator keep no older versions of an object, so there are no events of the type {name}."
        ))),
        "google.cloud.pubsub.topic.v1.messagePublished" | "google.cloud.audit.log.v1.written" => {
            Err(Error::Invalid(format!(
                "The simulator does not deliver events of the type {name}. It has the ones of Cloud Storage."
            )))
        }
        _ => {
            let short: String = name.chars().take(100).collect();
            Err(Error::Invalid(format!(
                "There is no event type {short:?} in the simulator. providers.list has the ones that it delivers."
            )))
        }
    }
}

#[derive(Debug, PartialEq, Eq)]
pub struct Selection<'a> {
    pub event_type: &'a str,
    pub bucket: &'a str,
    pub workflow_location: &'a str,
    pub workflow_id: &'a str,
}

pub fn select<'a>(project: &str, input: Config<'a>) -> Result<Selection<'a>, Error> {
    let mut event_type = "";
    let mut bucket = "";
    for filter in input.filters {
        if !filter.operator.is_empty() {
            return Err(invalid(
                "The events of Cloud Storage are filtered by exact values, so a filter has no operator.",
            ));
        }
        let slot = match filter.attribute {
            "type" => &mut event_type,
            "bucket" => &mut bucket,
            other => {
                let short: String = other.chars().take(64).collect();
                return Err(Error::Invalid(format!(
                    "There is no filter for the attribute {short:?}. The events of Cloud Storage have type and bucket."
                )));
            }
        };
        if !slot.is_empty() || filter.value.is_empty() {
            return Err(Error::Invalid(format!(
                "The filter for {} needs one value.",
                filter.attribute
            )));
        }
        *slot = filter.value;
    }
    if event_type.is_empty() {
        return Err(invalid("A trigger needs a filter for the attribute type."));
    }
    check_type(event_type)?;
    if bucket.is_empty() {
        return Err(invalid(
            "The events of Cloud Storage need a filter for the attribute bucket.",
        ));
    }
    if !matches!(input.content_type, "" | "application/json") {
        return Err(invalid(
            "The simulator writes events only as application/json, so eventDataContentType can only be that.",
        ));
    }
    if input.retry_policy_present {
        return Err(invalid(
            "A retryPolicy can be set only for Cloud Run destinations, which the simulator does not have. A function has one in its eventTrigger.",
        ));
    }
    if !input.cloud_function.is_empty() {
        return Err(invalid(
            "destination.cloudFunction is set by the service. Give the function an eventTrigger with the Cloud Functions API.",
        ));
    }
    let prefix = format!("projects/{project}/locations/");
    let (location, id) = input
        .workflow
        .strip_prefix(prefix.as_str())
        .and_then(|path| path.split_once("/workflows/"))
        .filter(|(location, id)| {
            (1..=63).contains(&location.len())
                && location.bytes().all(region_char)
                && (1..=64).contains(&id.len())
                && id.bytes().all(|c| c.is_ascii_alphanumeric() || matches!(c, b'_' | b'-'))
        })
        .ok_or_else(|| Error::Invalid(format!(
            "destination.workflow must be projects/{project}/locations/LOCATION/workflows/WORKFLOW."
        )))?;
    Ok(Selection {
        event_type,
        bucket,
        workflow_location: location,
        workflow_id: id,
    })
}

#[derive(Clone, Copy)]
pub enum Change<'a> {
    Create { exists: bool, project_count: usize },
    Patch { previous_type: &'a str },
}

/// Called after checking workflow existence. Supply None for a bucket outside
/// the current project or environment. The result is the stored destination.
impl Selection<'_> {
    pub fn destination(
        &self,
        location: &str,
        bucket_location: Option<&str>,
        change: Change<'_>,
    ) -> Result<String, Error> {
        if let Change::Patch { previous_type } = change
            && previous_type != self.event_type
        {
            return Err(Error::Invalid(format!(
                "The type of a trigger cannot change. Create another trigger for {}.",
                self.event_type
            )));
        }
        let short = || self.bucket.chars().take(100).collect::<String>();
        let Some(at) = bucket_location else {
            return Err(Error::Invalid(format!(
                "The bucket {:?} does not exist in the project.",
                short()
            )));
        };
        if at.to_lowercase() != location {
            return Err(Error::Invalid(format!(
                "The bucket {:?} is in {} and the trigger in {location}. A trigger is in the location of its bucket.",
                short(),
                at.to_lowercase()
            )));
        }
        match change {
            Change::Create { exists: true, .. } => Err(Error::AlreadyExists),
            Change::Create {
                project_count: 50..,
                ..
            } => Err(Error::Exhausted),
            _ => Ok(format!(
                "workflows/{}/{}",
                self.workflow_location, self.workflow_id
            )),
        }
    }
}

/// Apply before merging a patch or comparing a delete precondition.
pub fn check_owner(cloud_function: &str) -> Result<(), Error> {
    if cloud_function.is_empty() {
        Ok(())
    } else {
        Err(Error::FunctionOwned)
    }
}

pub fn delete(cloud_function: &str, etag: &str, seq: i64, updated: &str) -> Result<(), Error> {
    check_owner(cloud_function)?;
    if !etag.is_empty() && etag != format!("{seq}-{updated}") {
        return Err(Error::StaleEtag);
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    // Synthetic cases from internal/gcp/eventarc/eventarc_test.go TestTriggers.
    #[test]
    fn trigger_configuration() {
        const FINALIZED: &str = "google.cloud.storage.object.v1.finalized";
        let kind = Filter {
            attribute: "type",
            value: FINALIZED,
            operator: "",
        };
        let bucket = Filter {
            attribute: "bucket",
            value: "uploads",
            operator: "",
        };
        let filters = [bucket, kind];
        let input = Config {
            filters: &filters,
            content_type: "",
            retry_policy_present: false,
            cloud_function: "",
            workflow: "projects/demo-shop/locations/us-central1/workflows/greet",
        };
        let selected = select("demo-shop", input).unwrap();
        assert_eq!(selected.event_type, FINALIZED);
        assert_eq!(selected.bucket, "uploads");
        for (bad, want) in [
            (&[bucket][..], "filter for the attribute type"),
            (&[kind][..], "filter for the attribute bucket"),
            (&[kind, bucket, bucket][..], "needs one value"),
        ] {
            let result = select(
                "demo-shop",
                Config {
                    filters: bad,
                    ..input
                },
            );
            assert!(matches!(result, Err(Error::Invalid(message)) if message.contains(want)));
        }
        assert!(select("another", input).is_err());
        assert!(valid_trigger_id("made", true));
        assert!(!valid_trigger_id("Upper", true));
        assert!(!valid_trigger_id("made-", true));

        let create = |exists, project_count| Change::Create {
            exists,
            project_count,
        };
        let destination = |change| selected.destination("us", Some("US"), change);
        assert_eq!(
            destination(create(false, 49)).unwrap(),
            "workflows/us-central1/greet"
        );
        assert_eq!(destination(create(true, 50)), Err(Error::AlreadyExists));
        assert_eq!(destination(create(false, 50)), Err(Error::Exhausted));
        assert!(matches!(
            selected.destination("us", Some("US-EAST1"), create(true, 50)),
            Err(Error::Invalid(message)) if message.contains("is in us-east1")
        ));
        let patch = Change::Patch {
            previous_type: "google.cloud.storage.object.v1.deleted",
        };
        assert!(matches!(
            selected.destination("us", None, patch),
            Err(Error::Invalid(message)) if message.contains("cannot change")
        ));
        assert_eq!(
            delete("functions/us/f", "old", 1, "stamp"),
            Err(Error::FunctionOwned)
        );
        assert_eq!(delete("", "old", 1, "stamp"), Err(Error::StaleEtag));
        assert_eq!(delete("", "1-stamp", 1, "stamp"), Ok(()));
        assert_eq!(delete("", "", 1, "stamp"), Ok(()));
    }
}
