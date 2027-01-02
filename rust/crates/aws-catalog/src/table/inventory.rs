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

pub(super) fn metadata(service: &Service, spec: &Value) -> bool {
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
                | ("CreateDictionary", "create", "dictionary")
                | ("UpdateDictionary", "update", "dictionary")
                | ("DeleteDictionary", "delete", "dictionary")
                | ("ListDictionaries", "list", "dictionary")
                | ("ListQuestionSets", "list", "questionSet")
                | ("CreateQuestionSet", "create", "questionSet")
                | ("UpdateQuestionSet", "update", "questionSet")
                | ("DeleteQuestionSet", "delete", "questionSet")
                | ("DeleteQuestionSetVersion", "delete", "questionSetVersion")
                | ("ListFunctions", "list", "function")
                | ("ListFeeds", "list", "feed")
        ),
        // No roles are passed by API reads or tag changes. Tag writes validate before lookup.
        ("appsync", Some("appsync.preflight")) => {
            matches!(
                op,
                ("GetGraphqlApi", "read", "graphqlApi")
                    | ("ListGraphqlApis", "list", "graphqlApi")
                    | ("GetApi", "read", "api")
                    | ("ListApis", "list", "api")
            ) || (matches!(
                op,
                ("ListTagsForResource", "list-tags", "")
                    | ("TagResource", "tag", "")
                    | ("UntagResource", "untag", "")
            ) && spec["Lookup"] == "resourceArn")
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
                | ("TagResource", "tag", "")
                | ("UntagResource", "untag", "")
        ),
        // None of these operations uses the NFS port or names another authorization target.
        ("fsx", Some("fsx.preflight")) => matches!(
            op,
            ("DescribeFileCaches", "list", "fileCache")
                | ("UpdateSnapshot", "update", "snapshot")
                | ("DeleteBackup", "delete", "backup")
                | ("DeleteFileCache", "delete", "fileCache")
                | ("DescribeSnapshots", "list", "snapshot")
                | ("DescribeBackups", "list", "backup")
                | ("DescribeDataRepositoryAssociations", "list", "association")
                | ("TagResource", "tag", "")
                | ("UntagResource", "untag", "")
                | ("ListTagsForResource", "list-tags", "")
        ),
        _ => false,
    }
}

fn elemental_tags(doc: &mut Fields) -> attach::Checked {
    if let Some(Raw::Object(tags)) = doc.get("tags")
        && tags
            .keys()
            .any(|k| k.get(..4).is_some_and(|v| v.eq_ignore_ascii_case("aws:")))
    {
        return Err(crate::raw::Fault::invalid("Tag keys starting with aws: are reserved.").into());
    }
    Ok(())
}

pub(crate) const ELEMENTAL: &[Attachment] = &[
    (
        "elementalinference.CreateDictionary.check",
        Hook::Check(elemental_tags),
    ),
    (
        "elementalinference.Resources.dictionary.initDocument",
        Hook::Document(dictionary::init),
    ),
    (
        "elementalinference.CreateDictionary.record",
        Hook::Stored(dictionary::keep),
    ),
    (
        "elementalinference.UpdateDictionary.checkUpdate",
        Hook::Update(dictionary::same_language),
    ),
    (
        "elementalinference.UpdateDictionary.record",
        Hook::Stored(dictionary::keep),
    ),
    (
        "elementalinference.DeleteDictionary.checkDelete",
        Hook::Stored(dictionary::released),
    ),
    (
        "elementalinference.DeleteDictionary.record",
        Hook::Stored(dictionary::drop_entries),
    ),
    (
        "elementalinference.ExportDictionaryEntries.handle",
        Hook::Handle(dictionary::export),
    ),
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
    let (kind, member) = match q.call.name {
        "ListNodegroups" => ("nodegroup", "nodegroups"),
        "ListFargateProfiles" => ("fargateProfile", "fargateProfileNames"),
        _ => ("cluster", "clusters"),
    };
    let parent = attach::text(q.input, "clusterName");
    attach::only(q, &["include", "maxResults", "nextToken", "clusterName"])?;
    let invalid = |msg| attach::fault("validation", "InvalidParameterException", msg);
    if let Some(Raw::Array(items)) = q.input.get("include")
        && items
            .iter()
            .any(|v| !matches!(v, Raw::String(s) if s=="all"))
    {
        return Err(invalid("include accepts only all.").into());
    }
    let expired = |row: &crate::store::Row| {
        OffsetDateTime::parse(attach::text(&row.document, "simulatorDeleteAt"), &Rfc3339)
            .is_ok_and(|at| q.env.now - at >= time::Duration::seconds(5))
    };
    if kind == "cluster" {
        q.auth.authorize("*")?;
    } else {
        q.auth.authorize(&format!(
            "arn:aws:eks:{}:{}:cluster/{parent}",
            q.call.region, q.env.account
        ))?;
    }
    let tx = q.db.unchecked_transaction()?;
    if kind != "cluster" {
        match read::find_by(&tx, "eks", &q.call.region, "cluster", "", parent, "name") {
            Ok(row) if !expired(&row) => {}
            Ok(_) | Err(crate::store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
                let mut error = attach::fault(
                    "notfound",
                    "ResourceNotFoundException",
                    format!("No cluster found for name: {parent}."),
                );
                error
                    .fields
                    .insert("clusterName".into(), Raw::String(parent.into()));
                return Err(error.into());
            }
            Err(e) => return Err(e.into()),
        }
    }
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
        Some(Raw::String(token)) => page::page_after(token, call.name, &call.region, parent)
            .ok_or_else(|| invalid("The nextToken is not valid for this request."))?,
        _ => 0,
    };
    let mut names = Vec::new();
    let mut last = after;
    let mut out = Fields::new();
    for row in read::list(&tx, "eks", &call.region, kind, parent)? {
        if row.seq <= after {
            continue;
        }
        // eksPhase hides a deleted row after the five-second settling period.
        if expired(&row) {
            continue;
        }
        if names.len() == limit {
            out.insert(
                "nextToken".into(),
                Raw::String(page::page_token(call.name, &call.region, parent, last)),
            );
            break;
        }
        last = row.seq;
        names.push(Raw::String(row.name));
    }
    out.insert(member.into(), Raw::Array(names));
    Ok(out)
}

pub(crate) mod bundles;
pub(crate) mod lex_versions;
pub(crate) mod recovery;
pub(crate) mod workspaces;

pub(crate) fn check_enrollment(fields: &mut Fields) -> attach::Checked {
    let status = attach::text(fields, "status");
    let invalid = |msg| attach::fault("validation", "InvalidParameterValueException", msg);
    if !matches!(status, "Active" | "Inactive") {
        return Err(invalid(
            "status must be Active or Inactive; Pending and Failed cannot be used to update the enrollment status.",
        ));
    }
    if matches!(fields.get("includeMemberAccounts"), Some(Raw::Bool(true))) {
        return Err(invalid(if status == "Inactive" {
            "includeMemberAccounts cannot be specified when opting out."
        } else {
            "The simulator enrolls no organization member accounts; includeMemberAccounts must be false."
        }));
    }
    Ok(())
}

fn current_enrollment(db: &rusqlite::Connection, region: &str) -> Result<Option<(String, i64)>> {
    use rusqlite::OptionalExtension;
    let row = db
        .query_row(
            "SELECT status, updated_ms FROM aws_co_enrollment WHERE region=?",
            [region],
            |r| Ok((r.get::<_, String>(0)?, r.get::<_, i64>(1)?)),
        )
        .optional()?;
    if row
        .as_ref()
        .is_some_and(|(status, _)| !matches!(status.as_str(), "Active" | "Inactive"))
    {
        return Err(attach::internal().into());
    }
    Ok(row)
}

// A regional flag only. No member accounts, role creation or recommendations.
pub(crate) fn update_enrollment(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    attach::only(q, &["status", "includeMemberAccounts"])?;
    q.auth.authorize("*")?;
    let status = attach::text(q.input, "status");
    let tx = crate::mutation::begin(q.call.request, q.db)?;
    let current = current_enrollment(&tx, &q.call.region)?;
    if current.as_ref().map_or("Inactive", |(s, _)| s.as_str()) != status {
        let now = q.env.now.unix_timestamp_nanos().div_euclid(1_000_000) as i64;
        crate::store::write::exactly_one(tx.execute(
            "INSERT INTO aws_co_enrollment(region,status,updated_ms) VALUES(?,?,?)
             ON CONFLICT(region) DO UPDATE SET status=excluded.status,updated_ms=excluded.updated_ms",
            rusqlite::params![q.call.region,status,now],
        ))?;
    }
    let reply = attach::reply(q, &serde_json::json!({"status":status}))?;
    crate::mutation::commit(q.call.request, tx)?;
    Ok(reply)
}

pub(crate) fn enrollment(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    attach::only(q, &[])?;
    q.auth.authorize("*")?;
    let row = current_enrollment(q.db, &q.call.region)?;
    let mut value = serde_json::json!({"status":"Inactive","memberAccountsEnrolled":false});
    if let Some((status, ms)) = row {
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

pub(super) fn appsync_tags(input: &Fields) -> attach::Checked {
    let bad = |message| attach::refuse("BadRequestException", message);
    if attach::text(input, "resourceArn").contains('\0') {
        return Err(bad(
            "resourceArn must not contain the character U+0000.".to_owned()
        ));
    }
    if let Some(Raw::Object(tags)) = input.get("tags") {
        for (key, value) in tags {
            if key.contains('\0') {
                return Err(bad(
                    "tags.key must not contain the character U+0000.".to_owned()
                ));
            }
            if matches!(value, Raw::String(s) if s.contains('\0')) {
                return Err(bad(format!(
                    "tags.{key} must not contain the character U+0000."
                )));
            }
            // The reference pattern's '+-=' is an inclusive ASCII range.
            if !(1..=128).contains(&key.len())
                || key.starts_with("aws:")
                || !key
                    .bytes()
                    .all(|b| b.is_ascii_alphabetic() || matches!(b, b' ' | b'_' | b'+'..=b'='))
            {
                return Err(bad(format!(
                    "Tag key {key:?} must be 1 to 128 of the characters the TagKey pattern allows and must not start with aws:."
                )));
            }
        }
    }
    Ok(())
}

pub(crate) mod datasync;
mod dictionary;
pub(crate) mod fsx;
pub(crate) mod jobs;
pub(crate) mod notifications;
pub(crate) mod questions;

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
