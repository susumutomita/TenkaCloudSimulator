//! Download the output of a job, whole or in part.
use super::{
    Ruled, authorize, invalid,
    job::{Action, Job, bounds},
    millis, tree, vault,
};
use base64::{Engine, engine::general_purpose::STANDARD};
use serde_json::json;
use tenka_sim_aws_catalog::{
    attach::{Input, reply, text},
    authorize::internal,
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw::Raw,
    references::Result,
};

/// The requested bytes of an output of this size.
fn part(range: &str, total: i64) -> Ruled<(i64, i64)> {
    let Some((start, end)) = range.strip_prefix("bytes=").and_then(bounds) else {
        return Err(invalid(
            "Range must have the form bytes=StartByteValue-EndByteValue.",
        ));
    };
    if start > end || end >= total {
        return Err(invalid(format!(
            "Range {range} lies outside the {total} bytes of job output."
        )));
    }
    Ok((start, end))
}

pub(super) fn get(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let arn = authorize(q)?;
    vault(q.db, &arn)?;
    let now = millis(q);
    let job = Job::find(q.db, &arn, text(q.input, "jobId"), now, true)?;
    if now < job.completes {
        return Err(invalid(format!(
            "The job is not currently available for download: {}",
            job.id
        ))
        .into());
    }
    let total = job.output.len() as i64;
    let (mut start, mut end) = (0, total - 1);
    let mut out =
        json!({"status": 200, "acceptRanges": "bytes", "contentType": "application/json"});
    if let Some(Raw::String(range)) = q.input.get("range") {
        (start, end) = part(range, total)?;
        out["status"] = json!(206);
        out["contentRange"] = json!(format!("bytes {start}-{end}/{total}"));
    }
    let bytes = job
        .output
        .get(start as usize..(end + 1) as usize)
        .ok_or_else(internal)?;
    out["body"] = json!(STANDARD.encode(bytes));
    if job.action == Action::Inventory.name() {
        return reply(q, &out);
    }
    out["contentType"] = json!("application/octet-stream");
    if !job.archive_description.is_empty() {
        out["archiveDescription"] = json!(job.archive_description);
    }
    // A checksum is sent only when both the retrieved and the downloaded
    // range are tree-hash aligned.
    if !job.range_hash.is_empty() && tree::aligned(start, end, total) {
        out["checksum"] = json!(tree::hash(bytes));
    }
    reply(q, &out)
}
