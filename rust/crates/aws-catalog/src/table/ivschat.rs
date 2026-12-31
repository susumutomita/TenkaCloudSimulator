//! IVS Chat stores room and logging settings without contacting destinations.
use super::{Failure, Fault, Fields, Service, Value};
use crate::raw::Raw;

pub(crate) fn handles(service: &Service, name: &str, spec: &Value) -> bool {
    if service.definition().model != "ivschat" {
        return false;
    }
    let (kind, resource, check) = match name {
        "CreateRoom" => ("create", "room", "ivschat.CreateRoom.check"),
        "CreateLoggingConfiguration" => (
            "create",
            "loggingConfiguration",
            "ivschat.CreateLoggingConfiguration.check",
        ),
        "UpdateLoggingConfiguration" => (
            "update",
            "loggingConfiguration",
            "ivschat.UpdateLoggingConfiguration.check",
        ),
        "TagResource" => ("tag", "", "ivschat.TagResource.check"),
        _ => return false,
    };
    super::text(spec, "Kind") == kind
        && super::text(spec, "Resource") == resource
        && spec["Check"] == check
        && spec.as_object().is_some_and(|fields| {
            fields
                .iter()
                .all(|(key, value)| key == "Check" || !service.is_callback(value))
        })
}

pub(crate) fn validate(input: &Fields) -> Result<(), Failure> {
    if let Some(Raw::Object(destination)) = input.get("destinationConfiguration")
        && destination.len() != 1
    {
        return Err(Fault::invalid(
            "destinationConfiguration must name exactly one of s3, cloudWatchLogs or firehose.",
        )
        .into());
    }
    if let Some(Raw::Object(tags)) = input.get("tags") {
        for (key, value) in tags {
            if key
                .get(..4)
                .is_some_and(|prefix| prefix.eq_ignore_ascii_case("aws:"))
            {
                return Err(
                    Fault::invalid("Tag keys starting with aws: are reserved for AWS.").into(),
                );
            }
            if key.bytes().any(|b| b.is_ascii_control())
                || matches!(value, Raw::String(s) if s.bytes().any(|b| b.is_ascii_control()))
            {
                return Err(Fault::invalid("Tags must not contain control characters.").into());
            }
        }
    }
    Ok(())
}
