//! The checks of a request before it is authorized.
use crate::iot::registry::{request, target};
use tenka_sim_aws_catalog::{
    attach::{Checked, fault, text},
    dispatch::Fields,
    raw::Raw,
};

const MAX_TARGETS: usize = 100;
const MAX_DETAILS: usize = 10;
const MAX_DETAIL_VALUE: usize = 1024;

/// Members whose behavior the simulator does not have, in the order in which
/// a request with several of them is refused.
const UNSUPPORTED: &[(&str, &str)] = &[
    ("abortConfig", "jobs are never aborted automatically"),
    (
        "destinationPackageVersions",
        "software package catalog versions are not implemented",
    ),
    (
        "documentParameters",
        "managed job templates are not implemented",
    ),
    (
        "documentSource",
        "job documents are not read from Amazon S3; send document",
    ),
    ("jobExecutionsRetryConfig", "executions are not retried"),
    (
        "jobExecutionsRolloutConfig",
        "every execution is created when the job is created",
    ),
    ("jobTemplateArn", "job templates are not implemented"),
    ("namespaceId", "no MQTT notification is sent"),
    (
        "presignedUrlConfig",
        "no pre-signed Amazon S3 URL is generated",
    ),
    ("schedulingConfig", "scheduled jobs are not simulated"),
    ("tags", "jobs cannot be tagged in the simulator"),
    ("timeoutConfig", "execution timers are not simulated"),
];

fn refuse_unsupported(input: &Fields) -> Checked {
    match UNSUPPORTED.iter().find(|(key, _)| input.contains_key(*key)) {
        Some((member, reason)) => Err(request(format!(
            "{member} is not supported by the simulator: {reason}."
        ))),
        None => Ok(()),
    }
}

pub(super) fn create(input: &mut Fields) -> Checked {
    refuse_unsupported(input)?;
    if text(input, "targetSelection") == "CONTINUOUS" {
        return Err(request(
            "targetSelection CONTINUOUS is not supported by the simulator: only SNAPSHOT jobs, whose targets are resolved when the job is created, are simulated.",
        ));
    }
    let Some(Raw::String(document)) = input.get("document") else {
        return Err(request(
            "document is required: the simulator does not read job documents from documentSource.",
        ));
    };
    if document
        .chars()
        .any(|c| c < ' ' && !matches!(c, '\t' | '\n' | '\r') || c == '\x7f')
    {
        return Err(request("document must not contain control characters."));
    }
    let targets = match input.get("targets") {
        Some(Raw::Array(items)) => items.as_slice(),
        _ => &[],
    };
    if targets.len() > MAX_TARGETS {
        return Err(fault(
            "validation",
            "LimitExceededException",
            format!("A job has at most {MAX_TARGETS} targets."),
        ));
    }
    for item in targets {
        let arn = match item {
            Raw::String(arn) => arn.as_str(),
            _ => "",
        };
        if target(arn).is_none() {
            return Err(request(format!(
                "Each target must be the ARN of a thing or a thing group: {arn}."
            )));
        }
    }
    Ok(())
}

/// The model of UpdateJob has only members that the list above covers.
pub(super) fn update(input: &mut Fields) -> Checked {
    refuse_unsupported(input)
}

pub(super) fn no_namespace(input: &Fields) -> Checked {
    if input.contains_key("namespaceId") {
        return Err(request(
            "namespaceId is not supported by the simulator: no job has a namespace.",
        ));
    }
    Ok(())
}

pub(super) fn state(input: &mut Fields) -> Checked {
    no_namespace(input)?;
    details(input)
}

fn details(input: &Fields) -> Checked {
    let Some(Raw::Object(details)) = input.get("statusDetails") else {
        return Ok(());
    };
    if details.len() > MAX_DETAILS {
        return Err(request(format!(
            "statusDetails holds at most {MAX_DETAILS} name/value pairs."
        )));
    }
    for (key, value) in details {
        if matches!(value, Raw::String(text) if text.chars().count() > MAX_DETAIL_VALUE) {
            return Err(request(format!(
                "The statusDetails value of {key} exceeds {MAX_DETAIL_VALUE} characters."
            )));
        }
    }
    Ok(())
}

pub(super) fn device(input: &mut Fields) -> Checked {
    if input.contains_key("stepTimeoutInMinutes") {
        return Err(request(
            "stepTimeoutInMinutes is not supported by the simulator: execution timers are not simulated.",
        ));
    }
    details(input)
}

pub(super) fn progress(input: &mut Fields) -> Checked {
    let status = text(input, "status");
    if from(status).is_empty() {
        return Err(request(format!(
            "A device sets status IN_PROGRESS, SUCCEEDED, FAILED or REJECTED; {status} is set only by AWS IoT Jobs."
        )));
    }
    device(input)
}

/// The states that a device may leave for this one. None for a state that
/// only the service sets.
pub(super) fn from(status: &str) -> &'static [&'static str] {
    match status {
        "IN_PROGRESS" => &["QUEUED", "IN_PROGRESS"],
        "SUCCEEDED" | "FAILED" | "REJECTED" => &["IN_PROGRESS"],
        _ => &[],
    }
}
