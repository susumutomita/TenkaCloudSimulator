//! Stored detector, model and draft definitions. Rules are opaque references.
use crate::{
    attach::{self, Attachment, Hook, Input, internal, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    references::Result,
    store::{self, Row, page, read, write},
    tags,
    value::{Failure, stamp},
};
use rusqlite::Connection;
use serde_json::{Value, json};
use std::collections::BTreeSet;
const SERVICE: &str = "frauddetector";
pub(crate) const HOOKS: &[Attachment] = &[
    ("frauddetector.PutDetector", Hook::Handle(definition)),
    ("frauddetector.CreateModel", Hook::Handle(definition)),
    ("frauddetector.UpdateModel", Hook::Handle(definition)),
    ("frauddetector.GetModels", Hook::Handle(list)),
    ("frauddetector.DescribeDetector", Hook::Handle(list)),
    ("frauddetector.CreateDetectorVersion", Hook::Handle(version)),
    ("frauddetector.GetDetectorVersion", Hook::Handle(version)),
    ("frauddetector.UpdateDetectorVersion", Hook::Handle(version)),
    (
        "frauddetector.UpdateDetectorVersionMetadata",
        Hook::Handle(version),
    ),
];

fn invalid(message: impl Into<String>) -> Failure {
    attach::fault("validation", "ValidationException", message)
}

fn limit(message: impl Into<String>) -> Failure {
    attach::fault("limit", "", message)
}

fn arn(q: &Lookup, path: &str) -> String {
    format!(
        "arn:aws:frauddetector:{}:{}:{path}",
        q.call.region, q.env.account
    )
}

fn find(db: &Connection, region: &str, kind: &str, parent: &str, id: &str) -> Result<Option<Row>> {
    match read::find_by(db, SERVICE, region, kind, parent, id, "id") {
        Ok(r) => Ok(Some(r)),
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => Ok(None),
        Err(e) => Err(e.into()),
    }
}

fn detector(db: &Connection, region: &str, id: &str) -> Result<()> {
    if find(db, region, "detector", "", id)?.is_none() {
        return Err(attach::missing(format!("The detector {id} does not exist.")).into());
    }
    Ok(())
}

fn apply_metadata(q: &Lookup, row: &mut Row) -> Result<()> {
    if let Some(v) = q.input.get("description") {
        row.document.insert("description".into(), v.clone());
    }
    row.document.insert(
        "lastUpdatedTime".into(),
        crate::raw::Raw::String(stamp::format(q.env.now)),
    );
    if let Some(v) = q.input.get("tags") {
        row.tags
            .extend(tags::tags_from(q.call.service.model(), "tagList", v));
    }
    tags::check_limit(q.call.service, &row.tags).map_err(Failure::from)?;
    Ok(())
}

fn definition(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    crate::frauddetector::check_tags(q.input)?;
    let region = &q.call.region;
    let model = q.call.name != "PutDetector";
    let update = q.call.name == "UpdateModel";
    let event = text(q.input, "eventTypeName");
    if model
        && !update
        && (!(1..=64).contains(&event.len())
            || !event
                .bytes()
                .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || matches!(b, b'_' | b'-')))
    {
        return Err(invalid(
            "eventTypeName must be 1 to 64 lowercase letters, digits, underscores or hyphens.",
        )
        .into());
    }
    let typ = text(q.input, "modelType");
    let name = text(q.input, if model { "modelId" } else { "detectorId" });
    let (kind, id, max) = if model {
        ("model", format!("{typ}/{name}"), 50)
    } else {
        ("detector", name.to_owned(), 100)
    };
    let target = arn(q, &format!("{kind}/{id}"));
    q.auth.authorize(&target)?;
    if !update {
        q.auth.authorize(&arn(q, &format!("event-type/{event}")))?;
    }
    let tx = mutation::begin(q.call.request, q.db)?;
    if !update && find(&tx, region, "eventType", "", event)?.is_none() {
        return Err(invalid(format!("The event type {event} does not exist.")).into());
    }
    let previous = find(&tx, region, kind, "", &id)?;
    let exists = previous.is_some();
    let mut row = if let Some(r) = previous {
        if model && !update {
            return Err(invalid(format!("The model {name} of type {typ} already exists.")).into());
        }
        let old = text(&r.document, "eventTypeName");
        if !model && old != event {
            return Err(invalid(format!("The detector {id} evaluates the event type {old}; the simulator does not move a detector to another event type.")).into());
        }
        r
    } else {
        if update {
            return Err(
                attach::missing(format!("The model {name} of type {typ} does not exist.")).into(),
            );
        }
        if read::count_kind(&tx, SERVICE, region, kind, "")? >= max {
            return Err(limit(format!("A Region holds at most {max} {kind}s.")).into());
        }
        let mut doc =
            json!({"arn":target,"eventTypeName":event,"createdTime":stamp::format(q.env.now)});
        if model {
            doc["modelId"] = json!(name);
            doc["modelType"] = json!(typ);
        } else {
            doc["detectorId"] = json!(name);
        }
        Row {
            service: SERVICE.into(),
            region: region.clone(),
            kind: kind.into(),
            id,
            name: name.into(),
            arn: target,
            seq: write::next_seq(&tx)?,
            document: attach::document(&doc)?,
            ..Default::default()
        }
    };
    apply_metadata(q, &mut row)?;
    if exists {
        write::update_row(&tx, &row)?
    } else {
        write::insert_row(&tx, &row)?
    }
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}

fn list(q: &mut Lookup, input: &Input, _: &mut Projection) -> Result<Fields> {
    let region = &q.call.region;
    let tx = q.db.unchecked_transaction()?;
    let (mut out, key, mut rows, default) = if q.call.name == "GetModels" {
        let typ = text(q.input, "modelType");
        let id = text(q.input, "modelId");
        if !id.is_empty() && typ.is_empty() {
            return Err(invalid(
                "modelType is required with modelId: a model is identified by its type and its ID.",
            )
            .into());
        }
        let path = if typ.is_empty() {
            "model/*".to_owned()
        } else if id.is_empty() {
            format!("model/{typ}/*")
        } else {
            format!("model/{typ}/{id}")
        };
        q.auth.authorize(&arn(q, &path))?;
        let mut rows = read::list(&tx, SERVICE, region, "model", "")?;
        rows.retain(|r| {
            (typ.is_empty() || text(&r.document, "modelType") == typ)
                && (id.is_empty() || r.name == id)
        });
        if !id.is_empty() && rows.is_empty() {
            return Err(
                attach::missing(format!("The model {id} of type {typ} does not exist.")).into(),
            );
        }
        (json!({}), "models", rows, 10)
    } else {
        let id = text(q.input, "detectorId");
        let target = arn(q, &format!("detector/{id}"));
        q.auth.authorize(&target)?;
        detector(&tx, region, id)?;
        (
            json!({"detectorId":id,"arn":target}),
            "detectorVersionSummaries",
            read::list(&tx, SERVICE, region, "detectorVersion", id)?,
            1000,
        )
    };
    let digest = store::fingerprint(input, &["nextToken", "maxResults"]).map_err(Failure::from)?;
    let token = text(q.input, "nextToken");
    if !token.is_empty() {
        let after = page::page_after(token, q.call.name, region, &digest).ok_or_else(|| {
            attach::fault("token", "", "Invalid pagination token for this request.")
        })?;
        rows.retain(|r| r.seq > after);
    }
    let size = attach::plain(q.input)?["maxResults"]
        .as_u64()
        .unwrap_or(default) as usize;
    if rows.len() > size {
        rows.truncate(size);
        let last = rows.last().ok_or_else(internal)?;
        out["nextToken"] = json!(page::page_token(q.call.name, region, &digest, last.seq));
    }
    out[key] = Value::Array(
        rows.iter()
            .map(|r| attach::plain(&r.document))
            .collect::<Result<_>>()?,
    );
    attach::reply(q, &out)
}

fn rules(body: &Value) -> Result<&[Value]> {
    for key in ["modelVersions", "externalModelEndpoints"] {
        if body[key].as_array().is_some_and(|a| !a.is_empty()) {
            return Err(invalid("modelVersions and externalModelEndpoints must be empty: the simulator trains no model version and imports no SageMaker model.").into());
        }
    }
    let rules = body["rules"]
        .as_array()
        .filter(|a| !a.is_empty())
        .ok_or_else(|| invalid("A detector version must have at least one rule."))?;
    let mut seen = BTreeSet::new();
    for rule in rules {
        if rule["detectorId"] != body["detectorId"] {
            return Err(
                invalid("Every rule of a detector version must belong to its detector.").into(),
            );
        }
        let id = rule["ruleId"].as_str().ok_or_else(internal)?;
        if !seen.insert(id) {
            return Err(invalid(format!("The rule {id} is listed more than once; a detector version holds one version of a rule.")).into());
        }
    }
    Ok(rules)
}

fn version(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    let region = &q.call.region;
    let parent = text(q.input, "detectorId");
    let id = text(q.input, "detectorVersionId");
    let create = q.call.name == "CreateDetectorVersion";
    let change = create || q.call.name == "UpdateDetectorVersion";
    let body = attach::plain(q.input)?;
    let refs = if change {
        crate::frauddetector::check_tags(q.input)?;
        rules(&body)?
    } else {
        &[]
    };
    let target = if change {
        format!("detector/{parent}")
    } else {
        format!("detector-version/{parent}/{id}")
    };
    q.auth.authorize(&arn(q, &target))?;
    let tx = mutation::begin(q.call.request, q.db)?;
    let kind = "detectorVersion";
    let existing = if create {
        detector(&tx, region, parent)?;
        None
    } else {
        let row = find(&tx, region, kind, parent, id)?.ok_or_else(|| {
            attach::missing(format!(
                "The detector version {id} of the detector {parent} does not exist."
            ))
        })?;
        let status = text(&row.document, "status");
        if status != "DRAFT" {
            if change {
                return Err(invalid(format!(
                    "Only a DRAFT detector version can be updated; version {id} is {status}."
                ))
                .into());
            }
            return Err(attach::fault(
                "unimplemented",
                "",
                "Only stored draft definitions are supported.",
            )
            .into());
        }
        if q.call.name == "GetDetectorVersion" {
            return attach::reply(q, &attach::plain(&row.document)?);
        }
        Some(row)
    };
    for rule in refs {
        let name = rule["ruleId"].as_str().ok_or_else(internal)?;
        let number = rule["ruleVersion"].as_str().ok_or_else(internal)?;
        if find(&tx, region, "rule", parent, &format!("{name}/{number}"))?.is_none() {
            return Err(attach::missing(format!(
                "The rule {name} version {number} does not exist in the detector {parent}."
            ))
            .into());
        }
    }
    let mut row = if let Some(row) = existing {
        row
    } else {
        let rows = read::list(&tx, SERVICE, region, kind, parent)?;
        if rows
            .iter()
            .filter(|r| text(&r.document, "status") == "DRAFT")
            .count()
            >= 100
        {
            return Err(limit("A detector holds at most 100 draft versions.").into());
        }
        let mut latest = 0;
        for row in rows {
            latest = latest.max(row.id.parse::<u64>().map_err(|_| internal())?);
        }
        if latest >= 99999 {
            return Err(limit(format!(
                "The detector {parent} has reached version 99999, the largest five-digit version."
            ))
            .into());
        }
        let id = (latest + 1).to_string();
        let target = arn(q, &format!("detector-version/{parent}/{id}"));
        let document = attach::document(&json!({
            "arn":target, "detectorId":parent, "detectorVersionId":id,
            "status":"DRAFT", "createdTime":stamp::format(q.env.now),
            "modelVersions":[], "externalModelEndpoints":[]
        }))?;
        Row {
            service: SERVICE.into(),
            region: region.clone(),
            kind: kind.into(),
            parent: parent.into(),
            name: id.clone(),
            id,
            arn: target,
            document,
            seq: write::next_seq(&tx)?,
            ..Default::default()
        }
    };
    if change {
        row.document.extend(attach::document(&json!({"rules":refs,"ruleExecutionMode":body["ruleExecutionMode"].as_str().unwrap_or("FIRST_MATCHED")}))?);
    }
    apply_metadata(q, &mut row)?;
    let result = if create {
        write::insert_row(&tx, &row)?;
        attach::reply(q, &attach::plain(&row.document)?)?
    } else {
        write::update_row(&tx, &row)?;
        Fields::new()
    };
    mutation::commit(q.call.request, tx)?;
    Ok(result)
}
