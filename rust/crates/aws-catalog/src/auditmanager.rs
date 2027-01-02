//! Manual questionnaires and custom frameworks. No assessments or collection.
use crate::{
    attach::{
        Attachment, Hook, Input, fault, generic, internal, issue, output, requested_tags, text,
    },
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::Raw,
    references::Result,
    store::{self, Row, read, write},
    value::{Failure, stamp},
};
use rusqlite::{Connection, Transaction};
use std::collections::BTreeSet;
const FRAMEWORK: &str = "assessmentFramework";

pub(crate) const HOOKS: &[Attachment] = &[
    (
        "auditmanager.CreateAssessmentFramework",
        Hook::Handle(framework),
    ),
    (
        "auditmanager.GetAssessmentFramework",
        Hook::Handle(framework),
    ),
    (
        "auditmanager.UpdateAssessmentFramework",
        Hook::Handle(framework),
    ),
    (
        "auditmanager.DeleteAssessmentFramework",
        Hook::Handle(framework),
    ),
    (
        "auditmanager.ListAssessmentFrameworks",
        Hook::Handle(framework),
    ),
    ("auditmanager.CreateControl", Hook::Handle(control)),
    (
        "auditmanager.CreateControl.authorizeResource",
        Hook::Target(|_, _| "*".into()),
    ),
    ("auditmanager.GetControl", Hook::Handle(control)),
    ("auditmanager.ListControls", Hook::Handle(control)),
    ("auditmanager.UpdateControl", Hook::Handle(control)),
    ("auditmanager.DeleteControl", Hook::Handle(control)),
    ("auditmanager.TagResource", Hook::Handle(control)),
    ("auditmanager.UntagResource", Hook::Handle(control)),
    ("auditmanager.ListTagsForResource", Hook::Handle(control)),
];

fn manual(doc: &Fields) -> bool {
    if [
        "description",
        "testingInformation",
        "actionPlanTitle",
        "actionPlanInstructions",
        "createdBy",
        "lastUpdatedBy",
    ]
    .iter()
    .any(|k| doc.contains_key(*k))
    {
        return false;
    }
    match doc.get("controlMappingSources") {
        None => true,
        Some(Raw::Array(items)) => items.iter().all(|item| {
            let Raw::Object(source) = item else {
                return false;
            };
            text(source, "sourceType") == "MANUAL" && !source.contains_key("troubleshootingText")
        }),
        _ => false,
    }
}

fn control(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let region = &q.call.region;
    let prefix = format!("arn:aws:auditmanager:{region}:{}:control/", q.env.account);
    if !manual(q.input)
        || (q.input.contains_key("resourceArn")
            && !text(q.input, "resourceArn").starts_with(&prefix)
            && !text(q.input, "resourceArn").starts_with(&format!(
                "arn:aws:auditmanager:{region}:{}:{FRAMEWORK}/",
                q.env.account
            )))
    {
        return Err(unsupported().into());
    }
    check_tags(q.input)?;
    if q.call.name != "DeleteControl" {
        manual_region(q.db, region)?;
        return generic(q, input, out);
    }
    let id = text(q.input, "controlId");
    q.auth.authorize(&format!("{prefix}{id}"))?;
    let tx = mutation::begin(q.call.request, q.db)?;
    manual_region(&tx, region)?;
    let row = find(&tx, region, "control", id)?;
    unlink(&tx, region, id, &stamp::format(q.env.now))?;
    write::delete_row(&tx, &row)?;
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}

fn unsupported() -> Failure {
    fault(
        "unimplemented",
        "",
        "Only manual controls and custom frameworks without assessments are supported.",
    )
}

fn check_tags(input: &Fields) -> Result<()> {
    if let Some(Raw::Object(tags)) = input.get("tags") {
        for key in tags.keys() {
            // Match Go's [a-zA-Z+-=._:/], including the range '+' through '='.
            if key.is_empty()
                || key.starts_with("aws:")
                || !key
                    .bytes()
                    .all(|b| b.is_ascii_alphabetic() || matches!(b, b'+'..=b'=' | b'_'))
            {
                return Err(fault(
                    "validation",
                    "ValidationException",
                    format!("Tag key {key:?} must match ^(?!aws:)[a-zA-Z+-=._:/]+$."),
                )
                .into());
            }
        }
    }
    Ok(())
}

fn manual_region(db: &Connection, region: &str) -> Result<()> {
    // Existing frameworks with the modeled sensitive field stay outside
    // the local lifecycle, including indirect changes through DeleteControl.
    if read::count_kind(db, "auditmanager", region, "assessment", "")? != 0
        || read::list_region(db, "auditmanager", region, FRAMEWORK)?
            .iter()
            .any(|row| {
                ["complianceType", "createdBy", "lastUpdatedBy"]
                    .iter()
                    .any(|k| row.document.contains_key(*k))
            })
        || read::list_region(db, "auditmanager", region, "control")?
            .iter()
            .any(|row| !manual(&row.document))
    {
        return Err(unsupported().into());
    }
    Ok(())
}

fn find(db: &Connection, region: &str, kind: &str, id: &str) -> Result<Row> {
    match read::find_by(db, "auditmanager", region, kind, "", id, "id") {
        Ok(row) => Ok(row),
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            let mut missing = fault(
                "notfound",
                "ResourceNotFoundException",
                format!("The {kind} {id} does not exist in this Region."),
            );
            missing
                .fields
                .insert("resourceType".into(), Raw::String(kind.into()));
            missing
                .fields
                .insert("resourceId".into(), Raw::String(id.into()));
            Err(missing.into())
        }
        Err(e) => Err(e.into()),
    }
}

fn invalid(message: impl Into<String>) -> Failure {
    fault("validation", "ValidationException", message)
}

fn sets(doc: &Fields) -> Result<&[Raw]> {
    match doc.get("controlSets") {
        Some(Raw::Array(sets)) => Ok(sets),
        _ => Err(internal().into()),
    }
}

// Persist references, never a snapshot of the control's mutable metadata.
fn control_sets(
    q: &mut Lookup<'_, '_, '_, '_>,
    known: &BTreeSet<String>,
) -> Result<(Raw, Vec<String>)> {
    let mut names = BTreeSet::new();
    let mut ids = BTreeSet::new();
    let mut distinct = BTreeSet::new();
    let mut controls = Vec::new();
    let mut result = Vec::new();
    let input = q.input;
    for item in sets(input)? {
        let Raw::Object(set) = item else {
            return Err(internal().into());
        };
        let name = text(set, "name");
        if !names.insert(name.to_owned()) {
            return Err(invalid(format!("Control set name {name:?} is repeated; an assessment identifies a control set by its name.")).into());
        }
        let id = if let Some(Raw::String(id)) = set.get("id") {
            if !known.contains(id) || !ids.insert(id.clone()) {
                return Err(invalid(format!(
                    "Control set id {id:?} is not a distinct control set of this framework."
                ))
                .into());
            }
            id.clone()
        } else {
            issue(q, "uuid")?
        };
        let mut seen = BTreeSet::new();
        let mut members = Vec::new();
        if let Some(Raw::Array(items)) = set.get("controls") {
            for member in items {
                let Raw::Object(member) = member else {
                    return Err(internal().into());
                };
                let key = text(member, "id");
                if !seen.insert(key) {
                    return Err(invalid(format!(
                        "Control {key} is repeated in control set {name:?}."
                    ))
                    .into());
                }
                if distinct.insert(key.to_owned()) {
                    controls.push(key.to_owned());
                }
                members.push(Raw::String(key.into()));
            }
        }
        result.push(Raw::Object(Fields::from([
            ("id".into(), Raw::String(id)),
            ("name".into(), Raw::String(name.into())),
            ("controls".into(), Raw::Array(members)),
        ])));
    }
    Ok((Raw::Array(result), controls))
}

fn unlink(tx: &Transaction<'_>, region: &str, id: &str, now: &str) -> Result<()> {
    for mut row in read::list(tx, "auditmanager", region, FRAMEWORK, "")? {
        let Some(Raw::Array(groups)) = row.document.get_mut("controlSets") else {
            return Err(internal().into());
        };
        let mut changed = false;
        for group in groups {
            let Raw::Object(group) = group else {
                return Err(internal().into());
            };
            let Some(Raw::Array(members)) = group.get_mut("controls") else {
                return Err(internal().into());
            };
            let before = members.len();
            members.retain(|m| !matches!(m,Raw::String(key) if key==id));
            changed |= members.len() != before;
        }
        if changed {
            row.document
                .insert("lastUpdatedAt".into(), Raw::String(now.into()));
            write::update_row(tx, &row)?;
        }
    }
    Ok(())
}

fn metadata(row: &Row) -> Result<Fields> {
    if row.document.contains_key("complianceType")
        || (row.kind == "control" && !manual(&row.document))
    {
        return Err(unsupported().into());
    }
    let mut doc = row.document.clone();
    doc.insert("arn".into(), Raw::String(row.arn.clone()));
    doc.insert("id".into(), Raw::String(row.id.clone()));
    Ok(doc)
}

fn view(q: &Lookup<'_, '_, '_, '_>, db: &Connection, row: &Row) -> Result<Fields> {
    let mut doc = metadata(row)?;
    doc.insert("type".into(), Raw::String("Custom".into()));
    doc.insert(
        "tags".into(),
        Raw::Object(
            row.tags
                .iter()
                .map(|(k, v)| (k.clone(), Raw::String(v.clone())))
                .collect(),
        ),
    );
    let Some(Raw::Array(groups)) = doc.get_mut("controlSets") else {
        return Err(internal().into());
    };
    for group in groups {
        let Raw::Object(group) = group else {
            return Err(internal().into());
        };
        let Some(Raw::Array(members)) = group.get_mut("controls") else {
            return Err(internal().into());
        };
        for member in members {
            let Raw::String(id) = member else {
                return Err(internal().into());
            };
            *member = Raw::Object(metadata(&find(db, &row.region, "control", id)?)?);
        }
    }
    output(q, Fields::from([("framework".into(), Raw::Object(doc))]))
}

fn list(q: &mut Lookup<'_, '_, '_, '_>) -> Result<Fields> {
    let region = &q.call.region;
    let scope = text(q.input, "frameworkType");
    let limit = match q.input.get("maxResults") {
        Some(Raw::Number(n)) => n.parse::<usize>().map_err(|_| internal())?,
        _ => 100,
    };
    let after = match q.input.get("nextToken") {
        Some(Raw::String(token)) => store::page::page_after(token, q.call.name, region, scope)
            .ok_or_else(|| invalid("The nextToken does not belong to this request."))?,
        _ => 0,
    };
    q.auth.authorize("*")?;
    manual_region(q.db, region)?;
    let mut out = Fields::new();
    let mut items = Vec::new();
    let mut last = 0;
    if scope == "Custom" {
        for row in read::list(q.db, "auditmanager", region, FRAMEWORK, "")? {
            if row.seq <= after {
                continue;
            }
            if items.len() == limit {
                out.insert(
                    "nextToken".into(),
                    Raw::String(store::page::page_token(q.call.name, region, scope, last)),
                );
                break;
            }
            let mut doc = metadata(&row)?;
            let groups = sets(&doc)?;
            let mut count = 0;
            for group in groups {
                let Raw::Object(group) = group else {
                    return Err(internal().into());
                };
                let Some(Raw::Array(members)) = group.get("controls") else {
                    return Err(internal().into());
                };
                count += members.len();
            }
            doc.insert(
                "controlSetsCount".into(),
                Raw::Number(groups.len().to_string()),
            );
            doc.remove("controlSets");
            doc.insert("type".into(), Raw::String("Custom".into()));
            doc.insert("controlsCount".into(), Raw::Number(count.to_string()));
            items.push(Raw::Object(doc));
            last = row.seq;
        }
    }
    out.insert("frameworkMetadataList".into(), Raw::Array(items));
    output(q, out)
}

fn framework(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    // Keep the SDK's sensitive compliance field and stored sensitive
    // control text outside this local metadata path.
    if q.input.contains_key("complianceType") {
        return Err(unsupported().into());
    }
    if q.call.name == "ListAssessmentFrameworks" {
        return list(q);
    }
    let region = q.call.region.clone();
    let base = format!("arn:aws:auditmanager:{region}:{}:", q.env.account);
    let create = q.call.name == "CreateAssessmentFramework";
    let update = q.call.name == "UpdateAssessmentFramework";
    check_tags(q.input)?;
    // The create path validates groups first, and checks each distinct
    // control once. An update needs the stored set IDs before validation.
    let prepared = if create {
        Some(control_sets(q, &BTreeSet::new())?)
    } else {
        None
    };
    let id = if create {
        issue(q, "uuid")?
    } else {
        text(q.input, "frameworkId").to_owned()
    };
    let arn = format!("{base}{FRAMEWORK}/{id}");
    let tags = requested_tags(q, "tags");
    q.auth.authorize(&arn)?;
    if let Some((_, controls)) = &prepared {
        for key in controls {
            q.auth.authorize(&format!("{base}control/{key}"))?;
        }
    } else if update {
        for set in sets(q.input)? {
            let Raw::Object(set) = set else {
                return Err(internal().into());
            };
            if let Some(Raw::Array(entries)) = set.get("controls") {
                for entry in entries {
                    let Raw::Object(control) = entry else {
                        return Err(internal().into());
                    };
                    q.auth
                        .authorize(&format!("{base}control/{}", text(control, "id")))?;
                }
            }
        }
    }
    if !tags.is_empty() {
        q.auth.action("auditmanager:TagResource", &arn)?
    }
    let tx = mutation::begin(q.call.request, q.db)?;
    manual_region(&tx, &region)?;
    let now = Raw::String(stamp::format(q.env.now));
    let mut known = BTreeSet::new();
    let mut row = if create {
        Row {
            service: "auditmanager".into(),
            region: region.clone(),
            kind: FRAMEWORK.into(),
            arn,
            id,
            tags,
            document: Fields::from([("createdAt".into(), now.clone())]),
            ..Default::default()
        }
    } else {
        let row = find(&tx, &region, FRAMEWORK, &id)?;
        match q.call.name {
            "GetAssessmentFramework" => return view(q, &tx, &row),
            "DeleteAssessmentFramework" => {
                write::delete_row(&tx, &row)?;
                mutation::commit(q.call.request, tx)?;
                return Ok(Fields::new());
            }
            "UpdateAssessmentFramework" => {
                for group in sets(&row.document)? {
                    let Raw::Object(group) = group else {
                        return Err(internal().into());
                    };
                    known.insert(text(group, "id").to_owned());
                }
            }
            _ => return Err(internal().into()),
        }
        row
    };
    let (groups, controls) = match prepared {
        Some(groups) => groups,
        None => control_sets(q, &known)?,
    };
    if create && read::count_kind(&tx, "auditmanager", &region, FRAMEWORK, "")? >= 100 {
        return Err(fault(
            "limit",
            "ServiceQuotaExceededException",
            "The Region already has 100 custom frameworks, the default quota.",
        )
        .into());
    }
    for key in controls {
        find(&tx, &region, "control", &key)?;
    }
    row.document.insert("lastUpdatedAt".into(), now);
    row.document.insert("controlSets".into(), groups);
    for key in ["name", "description"] {
        if let Some(value) = q.input.get(key) {
            row.document.insert(key.into(), value.clone());
        }
    }
    if create {
        row.seq = write::next_seq(&tx)?;
        write::insert_row(&tx, &row)?;
    } else {
        write::update_row(&tx, &row)?;
    }
    let answer = view(q, &tx, &row)?;
    mutation::commit(q.call.request, tx)?;
    Ok(answer)
}
