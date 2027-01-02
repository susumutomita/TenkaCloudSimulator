//! The catalog decoder validates wire shapes. Resolve dataset references only
//! after PassDataSet, in the same transaction as the analysis mutation.
use super::*;
use std::collections::{BTreeMap, BTreeSet};

type Columns = BTreeMap<String, BTreeSet<String>>;
pub(super) struct Definition<'a> {
    pub raw: &'a Raw,
    pub sets: Vec<String>,
    pub sheets: Vec<Raw>,
    declared: BTreeMap<String, String>,
}

pub(super) fn checked(q: &Lookup, shape: &str, json: &str) -> Result<Raw> {
    let raw = Raw::Object(raw::json_object(json.as_bytes()).map_err(|_| internal())?);
    value::decode(
        q.call.service.model(),
        shape,
        &raw,
        shape,
        &Default::default(),
    )
    .map_err(|_| internal())?;
    Ok(raw)
}
pub(super) fn encode(v: &Raw) -> Result<String> {
    String::from_utf8(raw::encode(v).map_err(|_| internal())?).map_err(|_| internal().into())
}
fn entries<'a>(doc: &'a Fields, k: &str) -> impl Iterator<Item = &'a Fields> {
    let items = match doc.get(k) {
        Some(Raw::Array(a)) => a.as_slice(),
        _ => &[],
    };
    items.iter().filter_map(|r| match r {
        Raw::Object(v) => Some(v),
        _ => None,
    })
}

pub(super) fn validate_asset(input: &Fields) -> Result<()> {
    for k in [
        "SourceEntity",
        "Parameters",
        "ThemeArn",
        "Tags",
        "FolderArns",
    ] {
        if input.contains_key(k) {
            return Err(invalid(format!(
                "{k} is not supported by the simulator: the simulator keeps no templates, themes, folders, tags or parameter overrides."
            )));
        }
    }
    Ok(())
}
pub(super) fn parse<'a>(input: &'a Fields, name: &str) -> Result<Definition<'a>> {
    validate_asset(input)?;
    if input.contains_key("Permissions") {
        return Err(invalid(
            "Permissions is not supported by the simulator: the simulator shares dashboards only.",
        ));
    }
    if name.chars().any(char::is_control) {
        return Err(invalid("Name must not contain control characters."));
    }
    parse_body(input)
}
pub(super) fn parse_body(input: &Fields) -> Result<Definition<'_>> {
    let Some(raw @ Raw::Object(doc)) = input.get("Definition") else {
        return Err(invalid(
            "Definition is required: the simulator keeps no templates, so SourceEntity is not supported.",
        ));
    };
    let mut declared = BTreeMap::new();
    let mut sets = Vec::new();
    for entry in entries(doc, "DataSetIdentifierDeclarations") {
        let key = text(entry, "Identifier").ok_or_else(internal)?;
        let arn = text(entry, "DataSetArn").ok_or_else(internal)?.to_owned();
        if declared.insert(key.to_owned(), arn.clone()).is_some() {
            return Err(invalid(format!(
                "Dataset identifier {key} is declared twice."
            )));
        }
        if !sets.contains(&arn) {
            sets.push(arn);
        }
    }
    let sheets = entries(doc, "Sheets")
        .map(|s| {
            Raw::Object(
                s.iter()
                    .filter(|(k, _)| matches!(k.as_str(), "SheetId" | "Name"))
                    .map(|(k, v)| (k.clone(), v.clone()))
                    .collect(),
            )
        })
        .collect();
    Ok(Definition {
        raw,
        sets,
        sheets,
        declared,
    })
}

impl Definition<'_> {
    pub(super) fn check(&self, q: &Lookup, tx: &rusqlite::Transaction) -> Result<()> {
        let mut known = Columns::new();
        for (id, arn) in &self.declared {
            let row: Option<(String, String)> = tx
                .query_row(
                    "SELECT physical,columns FROM aws_qs_data_sets WHERE arn=? AND region=?",
                    params![arn, q.call.region],
                    |r| Ok((r.get(0)?, r.get(1)?)),
                )
                .optional()
                .map_err(store::Error::from)?;
            let (physical, names) = row.ok_or_else(|| {
                missing(format!(
                    "Dataset {arn} declared as {id} was not found in this account and Region."
                ))
            })?;
            checked(q, "PhysicalTableMap", &physical)?;
            let columns: BTreeSet<String> = serde_json::from_str(&names).map_err(|_| internal())?;
            if columns.is_empty() {
                return Err(internal().into());
            }
            known.insert(id.clone(), columns);
        }
        let Raw::Object(doc) = self.raw else {
            return Err(internal().into());
        };
        for field in entries(doc, "CalculatedFields") {
            let id = text(field, "DataSetIdentifier").ok_or_else(internal)?;
            let name = text(field, "Name").ok_or_else(internal)?;
            known
                .get_mut(id)
                .ok_or_else(|| {
                    invalid(format!(
                        "Calculated field {name} names the undeclared dataset identifier {id}."
                    ))
                })?
                .insert(name.into());
        }
        walk(self.raw, &known, "Definition")
    }
}

pub(super) fn walk(v: &Raw, known: &Columns, path: &str) -> Result<()> {
    match v {
        Raw::Object(doc) => {
            if let Some(id) = text(doc, "DataSetIdentifier") {
                let columns = known.get(id).ok_or_else(|| {
                    invalid(format!(
                        "{path} names the undeclared dataset identifier {id}."
                    ))
                })?;
                if let Some(name) = text(doc, "ColumnName")
                    && !columns.contains(name)
                {
                    return Err(invalid(format!(
                        "{path} names column {name}, which dataset identifier {id} does not have."
                    )));
                }
            }
            for (key, child) in doc {
                walk(child, known, &format!("{path}.{key}"))?;
            }
        }
        Raw::Array(items) => {
            for (i, child) in items.iter().enumerate() {
                walk(child, known, &format!("{path}[{i}]"))?;
            }
        }
        _ => {}
    }
    Ok(())
}
