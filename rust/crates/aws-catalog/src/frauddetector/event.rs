//! Definitions only. Event ingestion and forwarding stay disabled.
use super::*;
use std::collections::BTreeSet;

const REFS: [(&str, &str); 3] = [
    ("eventVariables", "variable"),
    ("labels", "label"),
    ("entityTypes", "entityType"),
];

pub(crate) fn handles(model: &str, spec: &Value) -> bool {
    model == MODEL
        && spec["Name"] == "PutEventType"
        && spec["Kind"] == "native"
        && spec["Check"] == "frauddetector.PutEventType.check"
        && spec["Handle"] == "frauddetector.PutEventType.handle"
        && spec.as_object().is_some_and(|m| m.len() == 4)
}

fn names<'a>(input: &'a Fields, key: &str) -> impl Iterator<Item = &'a str> {
    let items = match input.get(key) {
        Some(Raw::Array(items)) => items.as_slice(),
        _ => &[],
    };
    items.iter().filter_map(|v| match v {
        Raw::String(s) => Some(s.as_str()),
        _ => None,
    })
}

pub(crate) fn validate(input: &Fields) -> Result<(), Failure> {
    check_tags(input)?;
    if !matches!(input.get("eventIngestion"),Some(Raw::String(s)) if s=="DISABLED") {
        return Err(invalid(
            "eventIngestion must be DISABLED: the simulator stores no events, and AWS stores them unless ingestion is disabled.",
        ));
    }
    if let Some(Raw::Object(v)) = input.get("eventOrchestration")
        && !matches!(v.get("eventBridgeEnabled"), Some(Raw::Bool(false)))
    {
        return Err(invalid(
            "eventOrchestration.eventBridgeEnabled must be false: the simulator sends no prediction to Amazon EventBridge.",
        ));
    }
    for (member, _) in REFS {
        let mut seen = BTreeSet::new();
        for id in names(input, member) {
            if !seen.insert(id) {
                return Err(invalid(format!("{member} names {id} more than once.")));
            }
        }
    }
    Ok(())
}

pub(crate) fn put(q: &mut Lookup<'_, '_, '_, '_>) -> references::Result<Fields> {
    let Some(Raw::String(name)) = q.input.get("name") else {
        return Err(invalid("Missing name").into());
    };
    let region = &q.call.region;
    let arn = format!(
        "arn:aws:frauddetector:{region}:{}:event-type/{name}",
        q.env.account
    );
    q.auth.target(&arn, None, None)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    for (member, kind) in REFS {
        for id in names(q.input, member) {
            match read::find_by(&tx, MODEL, region, kind, "", id, "id") {
                Ok(_) => (),
                Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
                    let label = if kind == "entityType" {
                        "entity type"
                    } else {
                        kind
                    };
                    return Err(invalid(format!("The {label} {id} does not exist.")).into());
                }
                Err(e) => return Err(e.into()),
            }
        }
    }
    let stamp = Raw::String(
        q.env
            .now
            .format(&time::format_description::well_known::Rfc3339)
            .map_err(|_| store::Error::Invalid("event timestamp"))?,
    );
    let (mut row, existing) = match read::find_by(&tx, MODEL, region, "eventType", "", name, "id") {
        Ok(row) => (row, true),
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            if read::count_kind(&tx, MODEL, region, "eventType", "")? >= 100 {
                return Err(store::Error::Fault(Fault {
                    kind: "limit".into(),
                    message: "A Region holds at most 100 event types.".into(),
                })
                .into());
            }
            (
                Row {
                    service: MODEL.into(),
                    region: region.clone(),
                    kind: "eventType".into(),
                    id: name.clone(),
                    name: name.clone(),
                    arn: arn.clone(),
                    seq: write::next_seq(&tx)?,
                    document: Fields::from([
                        ("name".into(), Raw::String(name.clone())),
                        ("arn".into(), Raw::String(arn.clone())),
                        ("labels".into(), Raw::Array(vec![])),
                        ("createdTime".into(), stamp.clone()),
                    ]),
                    ..Row::default()
                },
                false,
            )
        }
        Err(e) => return Err(e.into()),
    };
    if row.arn != arn {
        return Err(store::Error::Invalid("Fraud Detector identity mismatch").into());
    }
    for key in ["eventVariables", "labels"] {
        if q.input.contains_key(key) {
            let retained: BTreeSet<_> = names(q.input, key).collect();
            for prior in names(&row.document, key) {
                if !retained.contains(prior) {
                    return Err(invalid(format!("{key} must keep {prior}: a variable or label cannot be removed from an event type.")).into());
                }
            }
        }
    }
    for key in [
        "description",
        "eventVariables",
        "labels",
        "entityTypes",
        "eventIngestion",
        "eventOrchestration",
    ] {
        if let Some(v) = q.input.get(key) {
            row.document.insert(key.into(), v.clone());
        }
    }
    row.document.insert("lastUpdatedTime".into(), stamp);
    if let Some(v) = q.input.get("tags") {
        row.tags
            .extend(tags::tags_from(q.call.service.model(), "tagList", v));
    }
    tags::check_limit(q.call.service, &row.tags).map_err(Failure::from)?;
    if existing {
        write::update_row(&tx, &row)?
    } else {
        write::insert_row(&tx, &row)?
    }
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}
