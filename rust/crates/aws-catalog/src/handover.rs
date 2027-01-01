//! Validate simulator-generated identity values against the official inputs
//! applications send them to. Contracts are independent of enabled services.
use crate::{model::Model, raw::Raw, value};
use anyhow::{Context, Result, bail, ensure};
use regex::Regex;
use std::{fmt::Write, sync::LazyLock};

#[cfg(test)]
mod tests;

const COGNITO: &str = "cognito-idp";
const CONTRACT: &str = include_str!("../../../../internal/aws/catalog/contracts/cognito-idp.json");

pub struct HandedOver<'a> {
    pub service: &'a str,
    pub operation: &'a str,
    /// A list implicitly selects its element, without an index or member name.
    pub members: &'a [&'a str],
    pub value: &'a str,
}

fn cognito() -> Result<Model> {
    let mut model: Model = serde_json::from_str(CONTRACT)
        .with_context(|| format!("catalog model {COGNITO} is malformed"))?;
    model.validate()?;
    // This contract is outside the catalog pattern export. Go's Perl
    // character classes are ASCII and its whitespace omits vertical tab.
    for shape in model.shapes.values_mut() {
        let normalized = match shape.pattern.as_deref() {
            Some(r"[\w\s+=.@-]+") => r"[0-9A-Za-z_\t\n\f\r +=.@-]+",
            Some(r"[\w-]+_[0-9a-zA-Z]+") => r"[0-9A-Za-z_-]+_[0-9a-zA-Z]+",
            Some(r"[\S]+") => r"[^\t\n\f\r ]+",
            _ => continue,
        };
        shape.pattern = Some(normalized.into());
    }
    Ok(model)
}

pub fn check(values: &[HandedOver<'_>]) -> Result<()> {
    let mut contract = None;
    for item in values {
        ensure!(
            item.service == COGNITO,
            "catalog model {} is not embedded",
            item.service
        );
        let model = match contract {
            Some(ref model) => model,
            None => contract.insert(cognito()?),
        };
        validate(model, item)?;
    }
    Ok(())
}

fn validate(model: &Model, item: &HandedOver<'_>) -> Result<()> {
    let service = item.service;
    let operation = item.operation;
    let op = model
        .operations
        .get(operation)
        .with_context(|| format!("catalog contract {service} has no operation {operation}"))?;
    let mut at = format!("{service} {operation}");
    let mut name = op.input.as_deref().unwrap_or_default();
    for &member in item.members {
        let next = model
            .shapes
            .get(name)
            .and_then(|shape| shape.members.get(member))
            .with_context(|| format!("{at} has no member {member}"))?;
        write!(at, ".{member}")?;
        name = &next.shape;
        let mut remaining = model.shapes.len();
        while let Some(list) = model.shapes.get(name).filter(|s| s.kind == "list") {
            ensure!(remaining > 0, "{at} has a recursive list");
            remaining -= 1;
            name = &list
                .member
                .as_ref()
                .with_context(|| format!("{at} has no list element"))?
                .shape;
        }
    }
    ensure!(
        model.shapes.get(name).is_some_and(|s| s.kind == "string"),
        "{at} is no string"
    );
    if let Err(error) = value::decode(
        model,
        name,
        &Raw::String(item.value.to_owned()),
        &at,
        &Default::default(),
    ) {
        bail!(
            "the simulator makes {}, which AWS refuses: {}",
            quote(item.value),
            error.fault.message
        );
    }
    Ok(())
}

// Unlike malformed Query names, a refused handover value is never clipped.
/// A text as the reference quotes it in a message (`%q`).
pub fn quote(text: &str) -> String {
    static PRINTABLE: LazyLock<Regex> = LazyLock::new(|| Regex::new(r"[\pL\pM\pN\pP\pS]").unwrap());
    let mut out = String::from("\"");
    for c in text.chars() {
        match c {
            '\x07' => out.push_str("\\a"),
            '\x08' => out.push_str("\\b"),
            '\t' => out.push_str("\\t"),
            '\n' => out.push_str("\\n"),
            '\x0b' => out.push_str("\\v"),
            '\x0c' => out.push_str("\\f"),
            '\r' => out.push_str("\\r"),
            '"' | '\\' => {
                out.push('\\');
                out.push(c);
            }
            c if c.is_ascii_control() => write!(out, "\\x{:02x}", c as u32).unwrap(),
            c if !c.is_ascii() && !PRINTABLE.is_match(c.encode_utf8(&mut [0; 4])) => {
                if c as u32 <= 0xffff {
                    write!(out, "\\u{:04x}", c as u32).unwrap()
                } else {
                    write!(out, "\\U{:08x}", c as u32).unwrap()
                }
            }
            c => out.push(c),
        }
    }
    out.push('"');
    out
}

// Mirrors entraclaims.SyntheticDomain and SyntheticEmail. A single canonical
// tenant/member pair represents the length and alphabet of every identity.
fn identity(tenant: &str, object: &str) -> Result<(String, String)> {
    static GUID: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new(r"^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$")
            .unwrap()
    });
    ensure!(
        GUID.is_match(tenant) && GUID.is_match(object),
        "noncanonical synthetic directory identity"
    );
    let domain = format!("tenant-{}.entra.invalid", &tenant[tenant.len() - 12..]);
    let email = format!("user-{object}@{domain}");
    Ok((domain, email))
}

/// Run after the CLI service-table early return and before delegation checks.
pub fn check_handed_over() -> Result<()> {
    let (domain, email) = identity(
        "02a94351-0532-4f1f-b1bd-d7362471dd30",
        "ae64c6ed-b921-462c-98c9-d620c2b3e7cd",
    )?;
    check(&[
        HandedOver {
            service: COGNITO,
            operation: "CreateIdentityProvider",
            members: &["IdpIdentifiers"],
            value: &domain,
        },
        HandedOver {
            service: COGNITO,
            operation: "AdminCreateUser",
            members: &["Username"],
            value: &email,
        },
        HandedOver {
            service: COGNITO,
            operation: "AdminCreateUser",
            members: &["UserAttributes", "Value"],
            value: &email,
        },
    ])
}
