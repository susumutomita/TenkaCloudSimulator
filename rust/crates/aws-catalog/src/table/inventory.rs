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
