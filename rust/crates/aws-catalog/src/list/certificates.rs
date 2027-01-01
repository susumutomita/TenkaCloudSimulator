//! Inventory over stored public metadata. Only the in-memory list rows change.
use crate::{
    dispatch::{Context, Fields},
    lookup::lookup_path,
    project::{Hooks, View},
    raw::Raw,
    store::Row,
    value::Failure,
};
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

// Go refreshes pending DNS requests before applying any filters. Refuse
// the entire list if it would need that separate validation workflow.
pub(super) fn refresh(doc: &mut Fields, now: OffsetDateTime, authority: bool) -> bool {
    let date = |key| OffsetDateTime::parse(text(doc, key), &Rfc3339).ok();
    let status = text(doc, "Status");
    let active = if authority { "ACTIVE" } else { "ISSUED" };
    if status == active && date("NotAfter").is_some_and(|end| now > end) {
        doc.insert("Status".into(), Raw::String("EXPIRED".into()));
    } else if !authority && status == "PENDING_VALIDATION" {
        if date("CreatedAt").is_some_and(|start| now - start >= Duration::hours(72)) {
            doc.insert("Status".into(), Raw::String("VALIDATION_TIMED_OUT".into()));
        } else if let Some(Raw::Array(domains)) = doc.get("DomainValidationOptions")
            && domains
                .iter()
                .any(|d| matches!(d, Raw::Object(item) if text(item, "ValidationMethod") == "DNS"))
        {
            return false;
        }
    }
    true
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
            (View::Pca, "ListCertificateAuthorities", "CertificateAuthority") => return Ok(()),
            (View::Acm, "ListCertificates", "CertificateSummary") => {}
            _ => return Err(crate::authorize::internal()),
        }
        if doc.contains_key("RenewalEligibility") {
            let eligible = text(doc, "Type") == "PRIVATE"
                && doc.get("Exported") == Some(&Raw::Bool(true))
                && text(doc, "Status") == "ISSUED";
            let value = if eligible { "ELIGIBLE" } else { "INELIGIBLE" };
            doc.insert("RenewalEligibility".into(), Raw::String(value.into()));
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
