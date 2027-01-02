//! Stored metadata only. No requests to feeds, routing or cluster runtimes.
use super::{Fields, Service, Value, text};
use crate::{
    attach::{self, Attachment, Hook, Input},
    lookup::Lookup,
    project::Projection,
    raw::Raw,
    references::Result,
    store::{page, read},
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

pub(super) fn read_only(service: &Service, spec: &Value) -> bool {
    let d = service.definition();
    let preflight = d.attributes.get("Preflight").and_then(Value::as_str);
    let op = (
        text(spec, "Name"),
        text(spec, "Kind"),
        text(spec, "Resource"),
    );
    match (d.model.as_str(), preflight) {
        // eiDue advances scheduled actions only for a schedule or a named feed.
        ("elementalinference", Some("elementalinference.preflight")) => matches!(
            op,
            ("GetDictionary", "read", "dictionary")
                | ("ListDictionaries", "list", "dictionary")
                | ("ListQuestionSets", "list", "questionSet")
                | ("ListFunctions", "list", "function")
                | ("ListFeeds", "list", "feed")
        ),
        // The tag read has neither stored input nor passed roles.
        ("appsync", Some("appsync.preflight")) => {
            op == ("ListTagsForResource", "list-tags", "") && spec["Lookup"] == "resourceArn"
        }
        // The separate route question is not part of these catalog reads.
        ("globalaccelerator", None) => matches!(
            op,
            ("DescribeAccelerator", "read", "accelerator")
                | ("ListAccelerators", "list", "accelerator")
                | (
                    "DescribeCustomRoutingAccelerator",
                    "read",
                    "customRoutingAccelerator"
                )
                | (
                    "ListCustomRoutingAccelerators",
                    "list",
                    "customRoutingAccelerator"
                )
                | ("ListTagsForResource", "list-tags", "")
        ),
        _ => false,
    }
}

pub(crate) const ELEMENTAL: &[Attachment] = &[
    (
        "elementalinference.Resources.dictionary.at",
        Hook::At(status),
    ),
    ("elementalinference.Resources.function.at", Hook::At(status)),
    ("elementalinference.Resources.feed.at", Hook::At(feed)),
];

fn status(doc: &mut Fields, _: OffsetDateTime) {
    let referenced = matches!(doc.get("references"),Some(Raw::Array(items)) if !items.is_empty());
    let value = if referenced {
        "REFERENCED"
    } else {
        "AVAILABLE"
    };
    doc.insert("status".into(), Raw::String(value.into()));
}

fn feed(doc: &mut Fields, _: OffsetDateTime) {
    if attach::text(doc, "status") == "CREATING" {
        doc.insert("status".into(), Raw::String("AVAILABLE".into()));
    }
}

pub(crate) fn clusters(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    attach::only(q, &["include", "maxResults", "nextToken"])?;
    let invalid = |msg| attach::fault("validation", "InvalidParameterException", msg);
    if let Some(Raw::Array(items)) = q.input.get("include")
        && items
            .iter()
            .any(|v| !matches!(v, Raw::String(s) if s=="all"))
    {
        return Err(invalid("include accepts only all.").into());
    }
    q.auth.authorize("*")?;
    let limit = match q.input.get("maxResults") {
        Some(Raw::Number(n)) => n
            .parse::<usize>()
            .ok()
            .filter(|n| (1..=100).contains(n))
            .ok_or_else(|| invalid("maxResults must be between 1 and 100."))?,
        _ => 100,
    };
    let call = q.call;
    let after = match q.input.get("nextToken") {
        Some(Raw::String(token)) => page::page_after(token, call.name, &call.region, "")
            .ok_or_else(|| invalid("The nextToken is not valid for this request."))?,
        _ => 0,
    };
    let mut names = Vec::new();
    let mut last = after;
    let mut out = Fields::new();
    for row in read::list(q.db, "eks", &call.region, "cluster", "")? {
        if row.seq <= after {
            continue;
        }
        // eksPhase hides a deleted row after the five-second settling period.
        if let Ok(at) =
            OffsetDateTime::parse(attach::text(&row.document, "simulatorDeleteAt"), &Rfc3339)
            && q.env.now - at >= time::Duration::seconds(5)
        {
            continue;
        }
        if names.len() == limit {
            out.insert(
                "nextToken".into(),
                Raw::String(page::page_token(call.name, &call.region, "", last)),
            );
            break;
        }
        last = row.seq;
        names.push(Raw::String(row.name));
    }
    out.insert("clusters".into(), Raw::Array(names));
    Ok(out)
}

pub(crate) mod recovery;
pub(crate) mod workspaces;

pub(crate) fn enrollment(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    use rusqlite::OptionalExtension;
    attach::only(q, &[])?;
    q.auth.authorize("*")?;
    let row =
        q.db.query_row(
            "SELECT status, updated_ms FROM aws_co_enrollment WHERE region=?",
            [&q.call.region],
            |r| Ok((r.get::<_, String>(0)?, r.get::<_, i64>(1)?)),
        )
        .optional()?;
    let mut value = serde_json::json!({"status":"Inactive","memberAccountsEnrolled":false});
    if let Some((status, ms)) = row {
        if !matches!(status.as_str(), "Active" | "Inactive") {
            return Err(crate::authorize::internal().into());
        }
        let at = OffsetDateTime::from_unix_timestamp_nanos(i128::from(ms) * 1_000_000)
            .map_err(|_| crate::authorize::internal())?;
        value["status"] = status.into();
        value["lastUpdatedTimestamp"] = crate::value::stamp::format(at).into();
    }
    attach::reply(q, &value)
}

pub(crate) fn xray_target(input: &mut Fields) -> attach::Checked {
    let arn = attach::text(input, "ResourceARN");
    let parts: Vec<_> = arn.splitn(6, ':').collect();
    if matches!(
        parts.as_slice(),
        ["arn", _, "xray", _, _, "sampling-rule/Default"]
    ) {
        return Err(crate::raw::Fault::invalid(
            "The Default sampling rule is built in and does not support tags in the simulator.",
        )
        .into());
    }
    Ok(())
}

pub(crate) const LOCATION: &[Attachment] = &[
    (
        "location.CreateTracker.check",
        Hook::Check(location_settings),
    ),
    (
        "location.UpdateTracker.check",
        Hook::Check(location_settings),
    ),
    (
        "location.CreateGeofenceCollection.check",
        Hook::Check(location_settings),
    ),
    (
        "location.UpdateGeofenceCollection.check",
        Hook::Check(location_settings),
    ),
    (
        "location.DescribeGeofenceCollection.handle",
        Hook::Handle(collection),
    ),
];

fn location_settings(input: &mut Fields) -> attach::Checked {
    // Only local name, description and filtering settings. No integrations.
    if [
        "EventBridgeEnabled",
        "KmsKeyId",
        "KmsKeyEnableGeospatialQueries",
    ]
    .iter()
    .any(|key| input.contains_key(*key))
    {
        return Err(crate::raw::Fault {
            kind: "unimplemented".into(),
            message: "Only local metadata is supported for this resource.".into(),
        }
        .into());
    }
    crate::checks::location_pricing(input)
        .map_err(|fault| attach::refuse("ValidationException", fault.message))
}

fn collection(q: &mut Lookup, _: &Input, out: &mut Projection) -> Result<Fields> {
    attach::only(q, &[])?;
    let res = attach::resource(q, "geofenceCollection")?;
    let tx = q.db.unchecked_transaction()?;
    let (mut row, _) = match q.lookup(res) {
        Err(crate::references::Error::Modeled(e)) if e.fault.kind == "notfound" => {
            return Err(attach::fault(
                "notfound",
                "ResourceNotFoundException",
                format!("Geofence collection {} does not exist.", q.identifier(res)),
            )
            .into());
        }
        result => result?,
    };
    let count: i64 = tx.query_row(
        "SELECT count(*) FROM aws_location_geofences WHERE collection=?",
        [&row.arn],
        |r| r.get(0),
    )?;
    tx.commit()?;
    row.document
        .insert("GeofenceCount".into(), Raw::Number(count.to_string()));
    Ok(out.output(&row)?)
}
