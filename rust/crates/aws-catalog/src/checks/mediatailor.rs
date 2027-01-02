//! Source-location, source and stopped-channel metadata only. No origin lookup.
use crate::{
    attach::{Attachment, Hook, fault},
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

fn metadata_tags(input: &Fields) -> Result<(), Failure> {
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
    Ok(())
}

pub(super) fn create(input: &Fields) -> Result<(), Failure> {
    metadata_tags(input)?;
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

// A single pair of stored windows has no fetcher or playback endpoint.
fn single_schedule(fields: &mut Fields) -> Result<(), Failure> {
    if fields.contains_key("RecurringPrefetchConfiguration")
        || matches!(fields.get("ScheduleType"), Some(Raw::String(kind)) if kind != "SINGLE")
    {
        return Err(fault(
            "unimplemented",
            "",
            "Only single prefetch schedules are supported.",
        ));
    }
    for field in ["Consumption", "Retrieval"] {
        let Some(Raw::Object(window)) = fields.get(field) else {
            return Err(fault(
                "unimplemented",
                "",
                "Both stored schedule windows are required locally.",
            ));
        };
        if window
            .keys()
            .any(|key| !matches!(key.as_str(), "StartTime" | "EndTime"))
        {
            return Err(fault(
                "unimplemented",
                "",
                "Only the start and end times of a window are supported.",
            ));
        }
    }
    Ok(())
}

// The ordinary delete checks child schedules in the same transaction.
// Do not delete a configuration used by a playback session or read the session body.
pub(crate) fn standalone(
    tx: &rusqlite::Transaction<'_>,
    row: &crate::store::Row,
) -> crate::references::Result<()> {
    if tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_mediatailor_sessions
         WHERE region=?1 AND (config=?2 OR config_seq=?3))",
        rusqlite::params![row.region, row.name, row.seq],
        |r| r.get::<_, bool>(0),
    )? {
        return Err(fault(
            "unimplemented",
            "",
            "Playback session cleanup is not supported.",
        )
        .into());
    }
    Ok(())
}

// These sites cover source, stopped-channel and schedule metadata. The
// common executor still performs its ordinary authorization, reference
// checks and atomic persistence. No playback endpoint is supplied here.
pub(crate) const HOOKS: &[Attachment] = &[
    (
        "mediatailor.CreatePrefetchSchedule.check",
        Hook::Check(single_schedule),
    ),
    (
        "mediatailor.DeletePlaybackConfiguration.handle",
        Hook::Handle(crate::attach::generic),
    ),
    (
        "mediatailor.TagResource.handle",
        Hook::Handle(|q, _, out| {
            metadata_tags(q.input)?;
            crate::tagging::checked(q, out)
        }),
    ),
    (
        "mediatailor.ListPrefetchSchedules.check",
        Hook::Check(|fields| {
            if matches!(fields.get("ScheduleType"), Some(Raw::String(s)) if s == "ALL") {
                fields.remove("ScheduleType");
            }
            Ok(())
        }),
    ),
    (
        "mediatailor.CreateVodSource.check",
        Hook::Check(|fields| metadata_tags(fields)),
    ),
    (
        "mediatailor.CreateLiveSource.check",
        Hook::Check(|fields| metadata_tags(fields)),
    ),
    (
        "mediatailor.CreateChannel.check",
        Hook::Check(|fields| {
            metadata_tags(fields)?;
            channel(fields)
        }),
    ),
    (
        "mediatailor.UpdateChannel.check",
        Hook::Check(|fields| channel(fields)),
    ),
    (
        "mediatailor.UpdateChannel.merged",
        Hook::Merged(|document, _| slate(document)),
    ),
];

fn number(value: Option<&Raw>) -> Option<f64> {
    match value {
        Some(Raw::Number(number)) => number.parse::<f64>().ok(),
        _ => None,
    }
}

fn range(fields: &Fields, member: &str, min: i32, max: i32) -> Result<(), Failure> {
    if number(fields.get(member))
        .is_some_and(|value| value < f64::from(min) || value > f64::from(max))
    {
        return Err(invalid(&format!(
            "{member} must be between {min} and {max} seconds."
        )));
    }
    Ok(())
}

fn channel(input: &Fields) -> Result<(), Failure> {
    if let Some(Raw::Array(outputs)) = input.get("Outputs") {
        for output in outputs {
            let Raw::Object(output) = output else {
                continue;
            };
            for settings in ["DashPlaylistSettings", "HlsPlaylistSettings"] {
                let Some(Raw::Object(playlist)) = output.get(settings) else {
                    continue;
                };
                range(playlist, "ManifestWindowSeconds", 30, 3600)?;
                range(playlist, "MinBufferTimeSeconds", 2, 60)?;
                range(playlist, "MinUpdatePeriodSeconds", 2, 60)?;
                range(playlist, "SuggestedPresentationDelaySeconds", 2, 60)?;
            }
        }
    }
    if let Some(Raw::Object(shift)) = input.get("TimeShiftConfiguration") {
        range(shift, "MaxTimeDelaySeconds", 0, 21600)?;
    }
    if input.contains_key("PlaybackMode") {
        slate(input)?;
    }
    Ok(())
}

fn slate(input: &Fields) -> Result<(), Failure> {
    let has_slate = !matches!(input.get("FillerSlate"), None | Some(Raw::Null));
    match input.get("PlaybackMode") {
        Some(Raw::String(mode)) if mode == "LINEAR" && !has_slate => {
            Err(invalid("A LINEAR channel requires FillerSlate."))
        }
        Some(Raw::String(mode)) if mode == "LOOP" && has_slate => {
            Err(invalid("A LOOP channel does not support FillerSlate."))
        }
        _ => Ok(()),
    }
}

#[cfg(all(test, any(feature = "all-services", feature = "service-mediatailor")))]
#[test]
fn source_and_stopped_channel_sites_are_registered_together() {
    let service = crate::load("mediatailor").unwrap().with_service_checks();
    for name in [
        "CreateVodSource",
        "CreateLiveSource",
        "CreateChannel",
        "UpdateChannel",
    ] {
        assert!(crate::table::supported(&service, name), "{name}");
    }
    assert!(!crate::table::supported(
        &service,
        "PutPlaybackConfiguration"
    ));
}
