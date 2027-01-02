//! Inventory over stored public metadata. Only in-memory response rows change.
use crate::{
    dispatch::{Context, Fields},
    lookup::lookup_path,
    project::{Hooks, View},
    raw::Raw,
    store::Row,
    value::Failure,
};
use rusqlite::{Connection, OptionalExtension};
use time::{Duration, OffsetDateTime, format_description::well_known::Rfc3339};

pub(crate) fn check(fields: &Fields) -> Result<(), Failure> {
    if let Some(Raw::Object(options)) = fields.get("Includes")
        && let Some(key) = options.keys().find(|key| key.as_str() != "keyTypes")
    {
        return Err(crate::attach::fault(
            "validation",
            "ValidationException",
            format!("Includes.{key} is not supported by the simulator; only keyTypes is."),
        ));
    }
    Ok(())
}

fn text<'a>(doc: &'a Fields, key: &str) -> &'a str {
    match doc.get(key) {
        Some(Raw::String(s)) => s,
        _ => "",
    }
}

// LocalPublicCNAME starts above the record name. A more specific zone
// shadows its parent even when the record is absent or the zone is ambiguous.
fn local_record(db: &Connection, name: &str) -> rusqlite::Result<Option<String>> {
    let mut suffix = name;
    while let Some((_, zone)) = suffix.split_once('.') {
        if zone.is_empty() {
            break;
        }
        let (count, id): (i64, Option<String>) = db.query_row(
            "SELECT count(*),min(id) FROM aws_route53_zones WHERE name=?",
            [zone],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )?;
        if count > 1 {
            return Ok(None);
        }
        if let Some(id) = id {
            return db.query_row(
                "SELECT document FROM aws_route53_records WHERE zone=? AND name=? AND type='CNAME'",
                [id.as_str(), name],
                |row| row.get(0),
            ).optional();
        }
        suffix = zone;
    }
    Ok(None)
}

// Shape of one stored CNAME. A single value and a nonnegative signed
// 32-bit TTL are required by the local Route 53 reader.
#[derive(serde::Deserialize)]
#[serde(rename_all = "PascalCase")]
struct SavedCname {
    name: String,
    #[serde(rename = "Type")]
    kind: String,
    #[serde(rename = "TTL")]
    ttl: i32,
    values: [String; 1],
}

// Only report pending when Go would leave every domain unchanged. A new
// match requires a stored transition, even if another domain is still pending.
fn stays_pending(db: &Connection, domains: &[Raw]) -> rusqlite::Result<bool> {
    let mut unresolved = false;
    for domain in domains {
        let Raw::Object(item) = domain else {
            return Ok(false);
        };
        if text(item, "ValidationStatus") == "SUCCESS" {
            continue;
        }
        let Some(Raw::Object(record)) = item.get("ResourceRecord") else {
            return Ok(false);
        };
        let name = text(record, "Name");
        let target = text(record, "Value");
        if name.is_empty() || target.is_empty() || text(record, "Type") != "CNAME" {
            return Ok(false);
        }
        unresolved = true;
        if let Some(document) = local_record(db, name)? {
            let Ok(saved) = serde_json::from_str::<SavedCname>(&document) else {
                return Ok(false);
            };
            if saved.name != name
                || saved.kind != "CNAME"
                || saved.ttl < 0
                || saved.values[0] == target
            {
                return Ok(false);
            }
        }
    }
    // A fully validated request would need issuance.
    Ok(unresolved)
}

pub(super) fn refresh(
    db: &Connection,
    doc: &mut Fields,
    now: OffsetDateTime,
    authority: bool,
) -> rusqlite::Result<bool> {
    let date = |key| OffsetDateTime::parse(text(doc, key), &Rfc3339).ok();
    let status = text(doc, "Status");
    let active = if authority { "ACTIVE" } else { "ISSUED" };
    if status == active && date("NotAfter").is_some_and(|end| now > end) {
        doc.insert("Status".into(), Raw::String("EXPIRED".into()));
    } else if !authority && status == "PENDING_VALIDATION" {
        if date("CreatedAt").is_some_and(|start| now - start >= Duration::hours(72)) {
            doc.insert("Status".into(), Raw::String("VALIDATION_TIMED_OUT".into()));
        } else if let Some(Raw::Array(domains)) = doc.get("DomainValidationOptions")
            && matches!(domains.first(), Some(Raw::Object(item)) if text(item, "ValidationMethod") == "DNS")
        {
            return stays_pending(db, domains);
        }
    }
    Ok(true)
}

pub(super) fn listed(input: &Fields, doc: &Fields) -> bool {
    let algorithm = match lookup_path(input, "Includes.keyTypes") {
        Some(Raw::Array(types)) => doc.get("KeyAlgorithm").is_some_and(|v| types.contains(v)),
        _ => matches!(text(doc, "KeyAlgorithm"), "RSA_1024" | "RSA_2048"),
    };
    algorithm
        && match input.get("CertificateStatuses") {
            Some(Raw::Array(states)) => doc.get("Status").is_some_and(|v| states.contains(v)),
            _ => true,
        }
}

pub(crate) fn describe(
    q: &mut crate::lookup::Lookup<'_, '_, '_, '_>,
    _: &crate::attach::Input,
    _: &mut crate::project::Projection<'_, '_>,
) -> crate::references::Result<Fields> {
    let call = q.call;
    crate::attach::only(q, &[])?;
    let authority = call.name == "DescribeCertificateAuthority";
    let resource = crate::attach::resource(
        q,
        if authority {
            "certificateAuthority"
        } else {
            "certificate"
        },
    )?;
    let (mut row, _) = q.lookup(resource)?;
    if !refresh(q.db, &mut row.document, q.env.now, authority)? {
        return Err(super::unsupported(call));
    }
    let mut view = crate::project::Projection {
        call,
        hooks: &mut Inventory,
    };
    Ok(view.output(&row)?)
}

pub(super) struct Inventory;
impl Hooks for Inventory {
    fn decorate(
        &mut self,
        view: View,
        call: &Context<'_>,
        _: &serde_json::Value,
        _: &Row,
        shape: &str,
        doc: &mut Fields,
    ) -> Result<(), Failure> {
        match (view, call.name, shape) {
            (
                View::Pca,
                "ListCertificateAuthorities" | "DescribeCertificateAuthority",
                "CertificateAuthority",
            ) => return Ok(()),
            (View::Acm, "ListCertificates", "CertificateSummary")
            | (View::Acm, "DescribeCertificate", "CertificateDetail") => {}
            _ => return Err(crate::authorize::internal()),
        }
        if doc.contains_key("RenewalEligibility") {
            let eligible = text(doc, "Type") == "PRIVATE"
                && doc.get("Exported") == Some(&Raw::Bool(true))
                && text(doc, "Status") == "ISSUED";
            let value = if eligible { "ELIGIBLE" } else { "INELIGIBLE" };
            doc.insert("RenewalEligibility".into(), Raw::String(value.into()));
        }
        if shape == "CertificateDetail" {
            if text(doc, "Status") == "VALIDATION_TIMED_OUT"
                && let Some(Raw::Array(domains)) = doc.get_mut("DomainValidationOptions")
            {
                for domain in domains {
                    if let Raw::Object(item) = domain
                        && text(item, "ValidationStatus") != "SUCCESS"
                    {
                        item.insert("ValidationStatus".into(), Raw::String("FAILED".into()));
                    }
                }
            }
            return Ok(());
        }
        if let Some(export) = lookup_path(doc, "Options.Export").cloned() {
            doc.insert("ExportOption".into(), export);
        }
        for key in ["KeyUsages", "ExtendedKeyUsages"] {
            if let Some(Raw::Array(items)) = doc.get_mut(key) {
                for item in items {
                    if let Raw::Object(fields) = item {
                        *item = fields.remove("Name").unwrap_or(Raw::Null);
                    }
                }
            }
        }
        Ok(())
    }
}
