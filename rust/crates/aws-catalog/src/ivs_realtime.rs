//! IVS RealTime configuration metadata. No participant tokens or media endpoints.
use crate::{
    Service,
    dispatch::Fields,
    members::text,
    raw::{Fault, Raw},
};
use serde_json::Value;

pub(crate) fn handles(service: &Service, name: &str, spec: &Value) -> bool {
    if service.definition().model != "ivs-realtime" {
        return false;
    }
    let (kind, resource) = match name {
        "CreateEncoderConfiguration" => ("create", "encoderConfiguration"),
        "CreateStorageConfiguration" => ("create", "storageConfiguration"),
        "CreateStage" => ("create", "stage"),
        "TagResource" => ("tag", ""),
        _ => return false,
    };
    text(spec, "Kind") == kind
        && text(spec, "Resource") == resource
        && text(spec, "Check") == format!("ivs-realtime.{name}.check")
        && spec.as_object().is_some_and(|fields| {
            fields
                .iter()
                .all(|(key, value)| key == "Check" || !service.is_callback(value))
        })
}

pub(crate) fn create(name: &str, input: &Fields) -> Result<(), Fault> {
    if name == "CreateStage" && input.contains_key("participantTokenConfigurations") {
        return Err(Fault::invalid(
            "participantTokenConfigurations is not supported: the simulator mints no participant token.",
        ));
    }
    tags(input)
}

pub(crate) fn tags(input: &Fields) -> Result<(), Fault> {
    let Some(Raw::Object(tags)) = input.get("tags") else {
        return Ok(());
    };
    for (key, value) in tags {
        if key
            .as_bytes()
            .get(..4)
            .is_some_and(|prefix| prefix.eq_ignore_ascii_case(b"aws:"))
        {
            return Err(Fault::invalid(
                "Tag keys starting with aws: are reserved for AWS.",
            ));
        }
        if key.bytes().any(|b| b.is_ascii_control())
            || matches!(value, Raw::String(s) if s.bytes().any(|b| b.is_ascii_control()))
        {
            return Err(Fault::invalid("Tags must not contain control characters."));
        }
    }
    Ok(())
}
