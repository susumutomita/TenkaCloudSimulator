//! The schema source is the same checked-in entity table as the Go catalog.
use super::{Checked, Fields, Raw, refuse, text};
use std::collections::{BTreeMap, BTreeSet};

const ENTITIES: &str = include_str!("../../../../../internal/aws/catalog/supplychain_entities.txt");
fn entity(name: &str) -> Option<Fields> {
    let line = ENTITIES
        .lines()
        .find(|line| line.split_once('|').is_some_and(|(id, _)| id == name))?;
    let (_, rest) = line.split_once('|')?;
    let (keys, columns) = rest.split_once('|')?;
    let mut title = String::new();
    for word in name.split('_') {
        let mut chars = word.chars();
        title.push(chars.next()?.to_ascii_uppercase());
        title.push_str(chars.as_str());
    }
    let mut fields = Vec::new();
    for item in columns.split_whitespace().chain(["connection_id:s!"]) {
        let (field, code) = item.trim_end_matches('!').split_once(':')?;
        let kind = match code {
            "s" => "STRING",
            "i" => "INT",
            "d" => "DOUBLE",
            "t" => "TIMESTAMP",
            _ => return None,
        };
        fields.push(Raw::Object(Fields::from([
            ("name".into(), Raw::String(field.into())),
            ("type".into(), Raw::String(kind.into())),
            ("isRequired".into(), Raw::Bool(item.ends_with('!'))),
        ])));
    }
    let keys = keys
        .split(',')
        .map(|key| Raw::Object(Fields::from([("name".into(), Raw::String(key.into()))])))
        .collect();
    Some(Fields::from([
        ("name".into(), Raw::String(title)),
        ("fields".into(), Raw::Array(fields)),
        ("primaryKeys".into(), Raw::Array(keys)),
    ]))
}

pub(super) fn initialize(doc: &mut Fields) {
    if text(doc, "namespace") == "asc"
        && let Some(schema) = entity(text(doc, "name"))
    {
        doc.insert("schema".into(), Raw::Object(schema));
    }
}
fn objects<'a>(doc: &'a Fields, key: &str) -> impl Iterator<Item = &'a Fields> {
    let list = match doc.get(key) {
        Some(Raw::Array(v)) => v.as_slice(),
        _ => &[],
    };
    list.iter().filter_map(|v| match v {
        Raw::Object(fields) => Some(fields),
        _ => None,
    })
}
pub(super) fn check(input: &mut Fields) -> Checked {
    let name = text(input, "name");
    let predefined;
    let schema = match (text(input, "namespace"), input.get("schema")) {
        ("asc", Some(_)) => {
            return Err(refuse(
                "ValidationException",
                "A dataset of the asc namespace has a predefined schema.",
            ));
        }
        ("asc", None) => {
            predefined = entity(name).ok_or_else(|| {
                refuse(
                    "ValidationException",
                    format!("{name} is not a data entity of the asc namespace."),
                )
            })?;
            &predefined
        }
        (_, Some(Raw::Object(fields))) => fields,
        _ => {
            return Err(refuse(
                "ValidationException",
                "A dataset outside the asc namespace needs a schema.",
            ));
        }
    };
    let mut kinds = BTreeMap::new();
    for field in objects(schema, "fields") {
        let name = text(field, "name");
        if kinds.insert(name, text(field, "type")).is_some() {
            return Err(refuse(
                "ValidationException",
                format!("The schema has the field {name} twice."),
            ));
        }
    }
    let mut used = BTreeSet::new();
    for key in objects(schema, "primaryKeys") {
        let name = text(key, "name");
        if !kinds.contains_key(name) || !used.insert(name) {
            return Err(refuse(
                "ValidationException",
                format!("The primary key field {name} must be a field of the schema, named once."),
            ));
        }
    }
    let Some(Raw::Object(spec)) = input.get("partitionSpec") else {
        return Ok(());
    };
    let mut seen = BTreeSet::new();
    for part in objects(spec, "fields") {
        let name = text(part, "name");
        let transform = match part.get("transform") {
            Some(Raw::Object(o)) => text(o, "type"),
            _ => "",
        };
        let Some(&kind) = kinds.get(name) else {
            return Err(refuse(
                "ValidationException",
                format!("The partition field {name} is not a field of the schema."),
            ));
        };
        if transform != "IDENTITY" && kind != "TIMESTAMP" {
            return Err(refuse(
                "ValidationException",
                format!(
                    "The partition transform {transform} needs a TIMESTAMP field; {name} is {kind}."
                ),
            ));
        }
        if !seen.insert((name, transform)) {
            return Err(refuse(
                "ValidationException",
                format!(
                    "The partition names the field {name} twice with the transform {transform}."
                ),
            ));
        }
    }
    Ok(())
}
#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn asc_schemas_have_unique_fields_and_resolved_keys() {
        for line in ENTITIES
            .lines()
            .filter(|line| !line.starts_with('#') && !line.is_empty())
        {
            let name = line.split('|').next().unwrap_or_default();
            let mut doc = Fields::from([
                ("namespace".into(), Raw::String("asc".into())),
                ("name".into(), Raw::String(name.into())),
            ]);
            assert!(check(&mut doc).is_ok(), "{name}");
            initialize(&mut doc);
            assert!(doc.contains_key("schema"));
            assert!(check(&mut doc).is_err());
        }
    }
}
