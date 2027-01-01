//! Standalone memberships and self-managed case records. No notifications,
//! paid subscription, external responders or monitoring.
use crate::{
    attach::{self, Attachment, Checked, Hook, Input, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::Raw,
    references::Result,
    store::{self, Row, read},
    value::{Failure, stamp},
};
use rusqlite::Transaction;
use std::collections::BTreeSet;

const MODEL: &str = "security-ir";
pub(crate) const HOOKS: &[Attachment] = &[
    (
        "security-ir.CreateMembership.check",
        Hook::Check(membership),
    ),
    (
        "security-ir.UpdateMembership.check",
        Hook::Check(membership),
    ),
    ("security-ir.CreateCase.check", Hook::Check(create)),
    (
        "security-ir.Resources.case.checkCreate",
        Hook::Stored(active),
    ),
    ("security-ir.UpdateCase.check", Hook::Check(check_update)),
    ("security-ir.UpdateCase.handle", Hook::Handle(change)),
    ("security-ir.UpdateCaseStatus.handle", Hook::Handle(change)),
    ("security-ir.CloseCase.handle", Hook::Handle(change)),
];

fn membership(input: &mut Fields) -> Checked {
    if input.get("coverEntireOrganization") == Some(&Raw::Bool(true)) {
        return Err(attach::refuse(
            "ValidationException",
            "The simulator account is not in an organization, so a membership cannot cover an entire organization.",
        ));
    }
    if items(input, "optInFeatures")
        .iter()
        .any(|v| matches!(v,Raw::Object(m) if m.get("isEnabled")==Some(&Raw::Bool(true))))
    {
        return Err(attach::refuse(
            "ValidationException",
            "The Triage feature monitors findings, which the simulator does not do; set isEnabled to false.",
        ));
    }
    Ok(())
}
fn refusal(code: &str, message: impl Into<String>) -> Failure {
    let mut f = attach::fault("validation", code, message);
    f.fields
        .insert("reason".into(), Raw::String("OTHER".into()));
    f
}
fn invalid(message: impl Into<String>) -> Failure {
    refusal("ValidationException", message)
}
fn active(_: &mut Lookup, tx: &Transaction<'_>, row: &mut Row) -> Result<()> {
    let in_region = |kind| read::list(tx, MODEL, &row.region, kind, "");
    if !in_region("membership")?
        .iter()
        .any(|m| text(&m.document, "membershipStatus") == "Active")
    {
        return Err(refusal(
            "SecurityIncidentResponseNotActiveException",
            "This Region has no active Security Incident Response membership.",
        )
        .into());
    }
    if in_region("case")?
        .iter()
        .filter(|c| text(&c.document, "caseStatus") != "Closed")
        .count()
        >= 100
    {
        let mut f = attach::fault(
            "limit",
            "ServiceQuotaExceededException",
            "This Region already has 100 active self-managed cases; close one first.",
        );
        for (k, v) in [
            ("resourceId", row.region.as_str()),
            ("resourceType", "case"),
            ("serviceCode", MODEL),
        ] {
            f.fields.insert(k.into(), Raw::String(v.into()));
        }
        return Err(f.into());
    }
    Ok(())
}
const LISTS: [(&str, usize); 5] = [
    ("watchers", 30),
    ("threatActorIpAddresses", 200),
    ("impactedServices", 600),
    ("impactedAwsRegions", 50),
    ("impactedAccounts", 200),
];
fn items<'a>(input: &'a Fields, key: &str) -> &'a [Raw] {
    match input.get(key) {
        Some(Raw::Array(items)) => items,
        _ => &[],
    }
}
fn identity(name: &str, v: &Raw) -> String {
    match v {
        Raw::String(s) => s.clone(),
        Raw::Object(m) if name == "watchers" => text(m, "email").to_lowercase(),
        Raw::Object(m) if name == "threatActorIpAddresses" => {
            format!("{}\0{}", text(m, "ipAddress"), text(m, "userAgent"))
        }
        Raw::Object(m) => text(m, "region").into(),
        _ => String::new(),
    }
}
fn keys(name: &str, values: &[Raw]) -> BTreeSet<String> {
    values.iter().map(|v| identity(name, v)).collect()
}
fn create(input: &mut Fields) -> Checked {
    if text(input, "resolverType") != "Self" {
        return Err(invalid(
            "The simulator has no AWS incident responders, so only resolverType Self (a self-managed case) can be created.",
        ));
    }
    for (name, _) in LISTS {
        let list = items(input, name);
        if keys(name, list).len() != list.len() {
            return Err(invalid(format!("The list {name} repeats an element.")));
        }
    }
    Ok(())
}
fn check_update(input: &mut Fields) -> Checked {
    if input.contains_key("caseMetadata") {
        return Err(invalid(
            "The simulator does not store case metadata entries.",
        ));
    }
    for (name, _) in LISTS {
        let add = items(input, &format!("{name}ToAdd"));
        let del = items(input, &format!("{name}ToDelete"));
        let (a, d) = (keys(name, add), keys(name, del));
        if a.len() != add.len() || d.len() != del.len() {
            return Err(invalid(format!(
                "The lists {name}ToAdd and {name}ToDelete must not repeat an element."
            )));
        }
        if !a.is_disjoint(&d) {
            return Err(invalid(format!(
                "The same {name} element is both added and deleted."
            )));
        }
    }
    Ok(())
}
fn edit(doc: &mut Fields, input: &Fields) -> Checked {
    for key in [
        "title",
        "description",
        "engagementType",
        "reportedIncidentStartDate",
        "actualIncidentStartDate",
    ] {
        if let Some(v) = input.get(key) {
            doc.insert(key.into(), v.clone());
        }
    }
    for (name, max) in LISTS {
        let (add, del) = (format!("{name}ToAdd"), format!("{name}ToDelete"));
        if !input.contains_key(&add) && !input.contains_key(&del) {
            continue;
        }
        let mut list = items(doc, name).to_vec();
        for gone in items(input, &del) {
            let key = identity(name, gone);
            let pos = list
                .iter()
                .position(|v| identity(name, v) == key)
                .ok_or_else(|| {
                    invalid(format!("The {name} element to delete is not on the case."))
                })?;
            if matches!(name, "watchers" | "threatActorIpAddresses")
                && let (Raw::Object(have), Raw::Object(want)) = (&list[pos], gone)
            {
                for (k, v) in want {
                    if k != "email" && have.get(k) != Some(v) {
                        return Err(invalid(format!(
                            "The element to delete differs from the stored one in {k}."
                        )));
                    }
                }
            }
            list.remove(pos);
        }
        let mut seen = keys(name, &list);
        for added in items(input, &add) {
            if !seen.insert(identity(name, added)) {
                return Err(invalid(format!(
                    "The {name} element to add is already on the case."
                )));
            }
            list.push(added.clone());
        }
        if list.len() > max {
            return Err(invalid(format!("A case holds at most {max} {name}.")));
        }
        doc.insert(name.into(), Raw::Array(list));
    }
    Ok(())
}
fn transition(from: &str, to: &str) -> bool {
    const DETECT: &str = "Detection and Analysis";
    const RECOVER: &str = "Containment, Eradication and Recovery";
    const AFTER: &str = "Post-incident Activities";
    matches!(
        (from, to),
        ("Submitted", DETECT)
            | (DETECT, RECOVER | AFTER)
            | (RECOVER, DETECT | AFTER)
            | (AFTER, RECOVER | DETECT)
    )
}

fn change(q: &mut Lookup, _: &Input, out: &mut Projection) -> Result<Fields> {
    let (mut row, _) = q.lookup(attach::resource(q, "case")?)?;
    let conflict = |message: &str| {
        let mut f = attach::fault("conflict", "ConflictException", message);
        f.fields
            .insert("resourceId".into(), Raw::String(row.id.clone()));
        f.fields
            .insert("resourceType".into(), Raw::String("case".into()));
        f
    };
    let from = text(&row.document, "caseStatus");
    if from == "Closed" {
        return Err(conflict("A closed case is read-only and cannot be reopened.").into());
    }
    let now = Raw::String(stamp::format(q.env.now));
    match q.call.name {
        "CloseCase" => {
            row.document
                .insert("caseStatus".into(), Raw::String("Closed".into()));
            row.document.insert("closedDate".into(), now.clone());
        }
        "UpdateCaseStatus" => {
            let to = text(q.input, "caseStatus");
            if !transition(from, to) {
                return Err(conflict(&format!(
                    "A self-managed case cannot change from {from} to {to}."
                ))
                .into());
            }
            row.document
                .insert("caseStatus".into(), Raw::String(to.into()));
        }
        "UpdateCase" => edit(&mut row.document, q.input)?,
        _ => return Err(attach::internal().into()),
    }
    row.document.insert("lastUpdatedDate".into(), now);
    let tx = mutation::begin(q.call.request, q.db)?;
    match store::write::update_row(&tx, &row) {
        Err(store::Error::Stale) => {
            return Err(conflict(
                "The resource changed concurrently; read it again before retrying.",
            )
            .into());
        }
        result => result?,
    }
    let answer = out.output(&row)?;
    mutation::commit(q.call.request, tx)?;
    Ok(answer)
}

#[test]
fn self_managed_case_edits() {
    let mut doc =
        crate::raw::json_object(br#"{"watchers":[{"name":"Alice","email":"alice@example.com"}]}"#)
            .unwrap();
    let change = |email: &str| {
        crate::raw::json_object(
            format!(r#"{{"watchersToDelete":[{{"email":"{email}"}}]}}"#).as_bytes(),
        )
        .unwrap()
    };
    assert!(edit(&mut doc, &change("bob@example.com")).is_err());
    edit(&mut doc, &change("ALICE@example.com")).unwrap();
    assert!(items(&doc, "watchers").is_empty());
    assert!(transition("Submitted", "Detection and Analysis"));
    assert!(!transition("Submitted", "Closed"));
    assert!(!transition("Closed", "Detection and Analysis"));
}
