//! Native Run Command JSON shapes. Authorization, dispatch and database
//! access are separate from this strict request/response codec.
use crate::{
    documents::strict,
    ec2::command_journal::{Command, Request, valid_id},
};
use serde::{Deserialize, Serialize};
use serde_json::Value;
use std::collections::BTreeMap;
use tenka_sim_guest::command::{DurableObservation as Observed, DurableState as State};
use tenka_sim_rules::monitoring::form::timestamp;
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

#[cfg(test)]
mod tests;

pub(super) enum Input {
    Send(Request),
    Get {
        command_id: String,
        instance_id: String,
    },
    List {
        invoked_after: String,
        max_results: usize,
        next_token: String,
    },
}

fn instance(id: &str) -> bool {
    id.len() == 19
        && id
            .strip_prefix("i-")
            .is_some_and(|s| s.bytes().all(|b| matches!(b,b'0'..=b'9'|b'a'..=b'f')))
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields, rename_all = "PascalCase")]
struct Get {
    command_id: String,
    instance_id: String,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Filter {
    key: String,
    value: String,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields, rename_all = "PascalCase")]
struct List {
    filters: [Filter; 1],
    max_results: Option<usize>,
    #[serde(default)]
    next_token: String,
}

pub(super) fn decode(operation: &str, raw: &[u8]) -> Option<Input> {
    if raw.len() > 48 << 10 {
        return None;
    }
    // The document scanner rejects nulls, duplicate keys (including escaped
    // aliases), excessive depth, invalid UTF-8 and trailing JSON before serde.
    let Value::Object(mut fields) = strict::parse(raw).ok()? else {
        return None;
    };
    match operation {
        "SendCommand" => {
            if fields.keys().any(|key| {
                !matches!(
                    key.as_str(),
                    "DocumentName" | "InstanceIds" | "Parameters" | "Comment" | "TimeoutSeconds"
                )
            }) {
                return None;
            }
            fields.entry("TimeoutSeconds").or_insert(3600.into());
            fields
                .entry("Comment")
                .or_insert_with(|| String::new().into());
            let mut request: Request = serde_json::from_value(Value::Object(fields)).ok()?;
            request.instance_ids.sort();
            (request.valid() && request.instance_ids.iter().all(|id| instance(id)))
                .then_some(Input::Send(request))
        }
        "GetCommandInvocation" => {
            let Get {
                command_id,
                instance_id,
            } = serde_json::from_value(Value::Object(fields)).ok()?;
            (valid_id(&command_id) && instance(&instance_id)).then_some(Input::Get {
                command_id,
                instance_id,
            })
        }
        "ListCommands" => {
            // serde structs also accept positional sequences. Go requires
            // one object, including the exact lower-case key and value names.
            if !fields.get("Filters")?.as_array()?.first()?.is_object() {
                return None;
            }
            let List {
                filters: [filter],
                max_results,
                next_token,
            } = serde_json::from_value(Value::Object(fields)).ok()?;
            let max_results = max_results.unwrap_or(50);
            (filter.key == "InvokedAfter"
                && (1..=50).contains(&max_results)
                && next_token.len() <= 512
                && timestamp(&filter.value)? >= 0)
                .then_some(Input::List {
                    invoked_after: filter.value,
                    max_results,
                    next_token,
                })
        }
        _ => None,
    }
}

#[derive(Serialize)]
#[serde(rename_all = "PascalCase")]
pub(super) struct Summary<'a> {
    command_id: &'a str,
    document_name: &'a str,
    instance_ids: &'a [String],
    parameters: &'a BTreeMap<String, Vec<String>>,
    comment: &'a str,
    requested_date_time: serde_json::Number,
    timeout_seconds: i64,
}
pub(super) fn summary<'a>(id: &'a str, r: &'a Request, at: i64) -> Summary<'a> {
    // Go JSON omits the decimal suffix for integral epoch seconds.
    let seconds = at as f64 / 1000.0;
    let requested_date_time = if seconds.fract() == 0.0 {
        (seconds as i64).into()
    } else {
        serde_json::Number::from_f64(seconds).expect("finite milliseconds")
    };
    Summary {
        command_id: id,
        document_name: &r.document_name,
        instance_ids: &r.instance_ids,
        parameters: &r.parameters,
        comment: &r.comment,
        requested_date_time,
        timeout_seconds: r.timeout_seconds,
    }
}

#[derive(Serialize)]
#[serde(rename_all = "PascalCase")]
pub(super) struct Invocation<'a> {
    command_id: &'a str,
    instance_id: &'a str,
    document_name: &'a str,
    comment: &'a str,
    status: &'static str,
    status_details: &'static str,
    response_code: i64,
    standard_output_content: &'a str,
    standard_error_content: &'a str,
    #[serde(skip_serializing_if = "String::is_empty")]
    execution_start_date_time: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    execution_end_date_time: String,
}

fn date(ms: i64) -> Option<String> {
    if ms == 0 {
        return Some(String::new());
    }
    OffsetDateTime::from_unix_timestamp_nanos(i128::from(ms) * 1_000_000)
        .ok()?
        .format(&Rfc3339)
        .ok()
}

pub(super) fn invocation<'a>(
    c: &'a Command,
    id: &'a str,
    o: &'a Observed,
) -> Option<Invocation<'a>> {
    let status = match o.state {
        State::Unknown => return None,
        State::InProgress => "InProgress",
        State::Rejected | State::Failed => "Failed",
        State::Success => "Success",
        State::TimedOut => "TimedOut",
    };
    let mut out = Invocation {
        command_id: &c.command_id,
        instance_id: id,
        document_name: &c.request.document_name,
        comment: &c.request.comment,
        status,
        status_details: status,
        response_code: -1,
        standard_output_content: "",
        standard_error_content: "",
        execution_start_date_time: date(o.started_at)?,
        execution_end_date_time: date(o.finished_at)?,
    };
    if o.state == State::Rejected {
        out.status_details = "Delivery rejected without execution";
    } else if o.state != State::InProgress {
        if o.cleanup_required || (o.state == State::Success && o.output_truncated) {
            return None;
        }
        out.response_code = o.exit_code;
        out.standard_output_content = &o.stdout;
        out.standard_error_content = &o.stderr;
    }
    Some(out)
}
