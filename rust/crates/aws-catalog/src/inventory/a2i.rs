//! Saved human-loop metadata. No task creation, worker actions or object access.
use super::*;
use rusqlite::{OptionalExtension, params};

pub(crate) const LOOPS: &[Attachment] = &[
    (
        "sagemaker-a2i-runtime.DescribeHumanLoop.handle",
        Hook::Handle(detail),
    ),
    (
        "sagemaker-a2i-runtime.DeleteHumanLoop.handle",
        Hook::Handle(detail),
    ),
    (
        "sagemaker-a2i-runtime.ListHumanLoops.handle",
        Hook::Handle(list),
    ),
];

fn invalid(message: &str) -> Failure {
    attach::fault("validation", "ValidationException", message)
}

fn detail(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    let region = &q.call.region;
    let name = text(q.input, "HumanLoopName");
    let arn = format!(
        "arn:aws:sagemaker:{region}:{}:human-loop/{name}",
        q.env.account
    );
    q.auth.authorize(&arn)?;
    let missing = || {
        attach::fault(
            "notfound",
            "ResourceNotFoundException",
            format!("Human loop {name} does not exist."),
        )
    };
    if q.call.name == "DeleteHumanLoop" {
        let tx = crate::mutation::begin(q.call.request, q.db)?;
        let removed = tx.execute(
            "DELETE FROM aws_a2i_human_loops WHERE region=? AND name=? AND arn=?
             AND status IN ('Completed','Stopped')",
            params![region, name, arn],
        )?;
        if removed == 0 {
            let exists: bool = tx.query_row(
                "SELECT EXISTS(SELECT 1 FROM aws_a2i_human_loops WHERE region=? AND name=? AND arn=?)",
                params![region,name,arn],
                |r|r.get(0),
            )?;
            return Err(if exists {
                invalid(&format!(
                    "Human loop {name} is InProgress; stop it before deleting it."
                ))
            } else {
                missing()
            }
            .into());
        }
        crate::mutation::commit(q.call.request, tx)?;
        return Ok(Fields::new());
    }
    let (flow, status, ms, uri): (String, String, i64, String) = q.db.query_row(
        "SELECT flow_arn,status,created_ms,output_uri FROM aws_a2i_human_loops WHERE region=? AND name=? AND arn=?",
        params![region, name, arn],
        |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?, r.get(3)?)),
    ).optional()?.ok_or_else(missing)?;
    let mut doc = json!({"HumanLoopArn":arn,"HumanLoopName":name,"FlowDefinitionArn":flow,"HumanLoopStatus":status,"CreationTime":timestamp(ms)?});
    if status == "Completed" && !uri.is_empty() {
        doc["HumanLoopOutput"] = json!({"OutputS3Uri":uri});
    }
    attach::reply(q, &doc)
}

fn list(q: &mut Lookup, input: &Input, _: &mut Projection) -> Result<Fields> {
    q.auth.authorize("*")?;
    let call = q.call;
    let flow = text(q.input, "FlowDefinitionArn");
    let desc = match text(q.input, "SortOrder") {
        "" | "Ascending" => false,
        "Descending" => true,
        _ => return Err(invalid("Invalid SortOrder.").into()),
    };
    let limit = match input.get("MaxResults") {
        Some(Canonical::Integer(n)) => *n as usize,
        _ => 100,
    };
    // Stored times have millisecond precision. Round both query bounds up
    // for an inclusive lower bound and an exclusive upper bound.
    let bound = |key: &str| match input.get(key) {
        Some(Canonical::Timestamp(t)) => {
            Some((-(-t.unix_timestamp_nanos()).div_euclid(1_000_000)) as i64)
        }
        _ => None,
    };
    let after = bound("CreationTimeAfter");
    let before = bound("CreationTimeBefore");
    let scope = format!("{flow}\0{desc}\0{after:?}\0{before:?}\0{limit}");
    // Resume at the first unseen tuple even if rows on the previous page
    // have been deleted. Sequence breaks ties at millisecond precision.
    let cursor_scope = |ms: i64| format!("{scope}\0{ms}");
    let (start, seq) = match q.input.get("NextToken") {
        Some(Raw::String(t)) => {
            let bad = || invalid("NextToken is not valid for this request.");
            let (ms, token) = t.split_once('.').ok_or_else(bad)?;
            let ms = ms.parse::<i64>().map_err(|_| bad())?;
            let seq = page::page_after(token, call.name, &call.region, &cursor_scope(ms))
                .ok_or_else(bad)?;
            (Some(ms), seq)
        }
        _ => (None, 0),
    };
    let (order, op) = if desc {
        ("created_ms DESC,seq DESC", "<=")
    } else {
        ("created_ms,seq", ">=")
    };
    let mut stmt = q.db.prepare(&format!("SELECT name,status,created_ms,seq FROM aws_a2i_human_loops
        WHERE region=?1 AND flow_arn=?2 AND (?3 IS NULL OR created_ms>=?3) AND (?4 IS NULL OR created_ms<?4)
        AND (?5 IS NULL OR (created_ms,seq) {op} (?5,?6))
        ORDER BY {order} LIMIT ?7"))?;
    let mut rows = stmt.query(params![
        call.region,
        flow,
        after,
        before,
        start,
        seq,
        limit as i64 + 1
    ])?;
    let mut items = Vec::new();
    let mut out = json!({});
    while let Some(row) = rows.next()? {
        if items.len() == limit {
            let ms = row.get(2)?;
            let token = page::page_token(call.name, &call.region, &cursor_scope(ms), row.get(3)?);
            out["NextToken"] = json!(format!("{ms}.{token}"));
            break;
        }
        items.push(json!({"HumanLoopName":row.get::<_,String>(0)?,"HumanLoopStatus":row.get::<_,String>(1)?,
            "CreationTime":timestamp(row.get(2)?)?,"FlowDefinitionArn":flow}));
    }
    out["HumanLoopSummaries"] = Value::Array(items);
    attach::reply(q, &out)
}
