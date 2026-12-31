//! Source-location metadata only. The Go catalog checks prefixes without resolving URLs.
use crate::{
    dispatch::Fields,
    raw::{Fault, Raw},
    value::Failure,
};
use std::collections::BTreeSet;

fn invalid(message: &str) -> Failure {
    Failure {
        fields: Fields::new(),
        fault: Fault::invalid(message),
        code: Some("ValidationException".into()),
    }
}

fn base_url(config: &Fields) -> &str {
    match config.get("BaseUrl") {
        Some(Raw::String(s)) => s,
        _ => "",
    }
}

fn absolute(url: &str) -> bool {
    url.starts_with("http://") || url.starts_with("https://")
}

pub(super) fn create(input: &Fields) -> Result<(), Failure> {
    if let Some(Raw::Object(tags)) = input.get("Tags")
        && tags.keys().any(|k| {
            k.get(..4)
                .is_some_and(|prefix| prefix.eq_ignore_ascii_case("aws:"))
        })
    {
        return Err(invalid(
            "Tag keys that start with aws: are reserved for AWS use.",
        ));
    }
    source_location(input)
}

pub(super) fn source_location(input: &Fields) -> Result<(), Failure> {
    if let Some(Raw::Object(http)) = input.get("HttpConfiguration")
        && !absolute(base_url(http))
    {
        return Err(invalid(
            "HttpConfiguration BaseUrl must include the protocol, such as https://.",
        ));
    }
    if let Some(Raw::Object(default)) = input.get("DefaultSegmentDeliveryConfiguration") {
        let url = base_url(default);
        if !url.is_empty() && !absolute(url) {
            return Err(invalid(
                "DefaultSegmentDeliveryConfiguration BaseUrl must be an absolute URL.",
            ));
        }
    }
    let Some(Raw::Array(configs)) = input.get("SegmentDeliveryConfigurations") else {
        return Ok(());
    };
    let mut names = BTreeSet::new();
    for item in configs {
        let Raw::Object(config) = item else { continue };
        let url = base_url(config);
        if !url.is_empty() && !absolute(url) && !url.starts_with('/') {
            return Err(invalid(
                "A segment delivery BaseUrl must be an absolute URL or a relative path starting with /.",
            ));
        }
        if let Some(Raw::String(name)) = config.get("Name")
            && !name.is_empty()
            && !names.insert(name)
        {
            return Err(invalid(
                "Segment delivery configuration names must be unique within a source location.",
            ));
        }
    }
    Ok(())
}
