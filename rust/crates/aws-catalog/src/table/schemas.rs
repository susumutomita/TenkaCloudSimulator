//! EventBridge Schemas local registry operations. Version rows are private
//! children of the schema and are never directly taggable.
use super::{Failure, Fault, Fields, Row, Service, text};
use crate::raw::Raw;
use serde_json::Value;
mod versions;
pub(crate) use versions::{describe, forget, record};

pub(crate) fn handles(s: &Service, op: &Value) -> bool {
    if s.definition().model != "schemas" {
        return false;
    }
    let name = text(op, "Name");
    let keys: &[&str] = match (name, text(op, "Kind"), text(op, "Resource")) {
        ("CreateRegistry", "create", "registry") => &["Check"],
        ("ListRegistries", "list", "registry") => &["Check", "Keep"],
        ("CreateSchema", "create", "schema") => &["Check", "Record"],
        ("UpdateSchema", "update", "schema")
        | ("DeleteSchemaVersion", "delete", "schemaVersion") => &["Record"],
        ("DescribeSchema", "read", "schema") => &["Handle"],
        ("ListSchemas" | "SearchSchemas", "list", "schema") => &["Keep"],
        ("TagResource", "tag", "")
        | ("UntagResource", "untag", "")
        | ("ListTagsForResource", "list-tags", "") => &["Check"],
        _ => return false,
    };
    keys.iter()
        .all(|key| op[*key] == format!("schemas.{name}.{}", key.to_ascii_lowercase()))
        && op.as_object().is_some_and(|fields| {
            fields
                .iter()
                .all(|(k, v)| !s.is_callback(v) || keys.contains(&k.as_str()))
        })
}

pub(crate) fn projection(s: &Service, res: &Value) -> bool {
    s.definition().model == "schemas"
        && res["Kind"] == "schema"
        && res["ProjectResponse"] == "schemas.Resources.schema.projectResponse"
}

fn string<'a>(fields: &'a Fields, key: &str) -> &'a str {
    match fields.get(key) {
        Some(Raw::String(s)) => s,
        _ => "",
    }
}
pub(super) fn names(input: &Fields) -> Result<(), Failure> {
    let registry = string(input, "RegistryName");
    let allowed = |b: u8| b.is_ascii_alphanumeric() || b"._-".contains(&b);
    if !(1..=64).contains(&registry.len())
        || registry.starts_with("aws.")
        || !registry.bytes().all(allowed)
    {
        return Err(Fault::invalid("RegistryName must have 1 to 64 letters, digits, periods, hyphens or underscores and not begin with aws.").into());
    }
    let name = string(input, "SchemaName");
    if input.contains_key("SchemaName")
        && (!(1..=385).contains(&name.len()) || !name.bytes().all(|b| allowed(b) || b == b'@'))
    {
        return Err(Fault::invalid("SchemaName must have 1 to 385 letters, digits, periods, hyphens, underscores or at signs.").into());
    }
    Ok(())
}
pub(super) fn scope(input: &Fields) -> Result<(), Failure> {
    let scope = string(input, "Scope");
    if !input.contains_key("Scope") || scope.eq_ignore_ascii_case("Local") {
        return Ok(());
    }
    if scope.eq_ignore_ascii_case("AWS") {
        return Err(Fault {
            kind: "unsupported".into(),
            message: "The simulator does not have the registries that AWS provides.".into(),
        }
        .into());
    }
    Err(Fault::invalid("Scope must be Local or AWS.").into())
}
pub(super) fn taggable(input: &Fields) -> Result<(), Failure> {
    let arn = string(input, "ResourceArn");
    if arn.contains(":schema-version/") {
        return Err(Fault {
            kind: "notfound".into(),
            message: format!("The resource {arn} does not exist."),
        }
        .into());
    }
    Ok(())
}
pub(crate) fn keep(name: &str, input: &Fields, row: &Row) -> bool {
    match name {
        "ListRegistries" => {
            string(&row.document, "RegistryName").starts_with(string(input, "RegistryNamePrefix"))
        }
        "ListSchemas" => {
            string(&row.document, "SchemaName").starts_with(string(input, "SchemaNamePrefix"))
        }
        "SearchSchemas" => {
            let text = ["SchemaName", "Description", "Content"]
                .map(|key| string(&row.document, key))
                .join("\n")
                .to_lowercase();
            let keywords = string(input, "Keywords").to_lowercase();
            !keywords.trim().is_empty()
                && keywords.split_whitespace().all(|word| text.contains(word))
        }
        _ => false,
    }
}

#[cfg(all(test, any(feature = "all-services", feature = "service-schemas")))]
#[test]
fn only_declared_operations() {
    let s = crate::load("schemas").unwrap();
    for name in s.model().routes.keys() {
        assert_eq!(
            super::supported(&s, name),
            s.model().operations.contains_key(name),
            "{name}"
        );
    }
}
