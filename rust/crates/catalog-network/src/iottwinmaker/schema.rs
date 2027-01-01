//! Property definitions of component types and what a type inherits.
use super::{
    Checked, MODEL, fields, flag, internal, invalid, items, object, plain, quota, text, word,
};
use crate::iottwinmaker::values::{self, Type};
use rusqlite::Connection;
use std::{
    collections::{BTreeMap, BTreeSet},
    rc::Rc,
};
use tenka_sim_aws_catalog::{
    dispatch::Fields,
    raw::Raw,
    store::{self, Row, read},
    value::Failure,
};

pub(super) const MAX_TYPES: usize = 1000;
const MAX_PROPERTIES: usize = 800;
const MAX_PARENTS: usize = 10;
const MAX_DEPTH: usize = 10;

type Result<T> = std::result::Result<T, Failure>;

/// A property of a component type, with the type that defines it.
#[derive(Clone)]
pub(super) struct Property {
    pub definition: Rc<Fields>,
    inherited: bool,
    origin: Rc<str>,
}
pub(super) type Properties = BTreeMap<String, Property>;

impl Property {
    pub(super) fn data_type(&self) -> Result<&Fields> {
        fields(&self.definition, "dataType").ok_or_else(internal)
    }

    /// The definition as the official output shows it.
    pub(super) fn shown(&self) -> Raw {
        let mut out = Fields::from([
            ("isInherited".into(), Raw::Bool(self.inherited)),
            ("isFinal".into(), Raw::Bool(false)),
            ("isImported".into(), Raw::Bool(false)),
        ]);
        for member in [
            "isTimeSeries",
            "isRequiredInEntity",
            "isExternalId",
            "isStoredExternally",
        ] {
            let value = Raw::Bool(flag(&self.definition, member));
            out.insert(member.into(), value);
        }
        let members = ["dataType", "defaultValue", "configuration", "displayName"];
        super::copy(&self.definition, &members, &mut out);
        Raw::Object(out)
    }
}

/// A property that is stored externally needs a function that reads it. The
/// simulator takes no functions, so such a property makes its type abstract.
pub(super) fn is_abstract(properties: &Properties) -> bool {
    let mut definitions = properties.values().map(|property| &property.definition);
    definitions.any(|definition| flag(definition, "isStoredExternally"))
}

#[derive(Clone)]
struct Known {
    properties: Rc<Properties>,
    /// The number of types on the longest way up from this one.
    height: usize,
}

/// The component types of a workspace.
pub(super) struct Types {
    rows: BTreeMap<String, Row>,
    // Types can share their ancestors, so each is resolved once.
    known: BTreeMap<String, Known>,
}
impl Types {
    pub(super) fn load(db: &Connection, region: &str, workspace: &str) -> store::Result<Self> {
        let rows = read::list(db, MODEL, region, "componentType", workspace)?;
        Ok(Self::new(rows))
    }
    fn new(rows: impl IntoIterator<Item = Row>) -> Self {
        let rows = rows.into_iter().map(|row| (row.id.clone(), row));
        Self {
            rows: rows.collect(),
            known: BTreeMap::new(),
        }
    }
    pub(super) fn get(&self, id: &str) -> Option<&Row> {
        self.rows.get(id)
    }
    pub(super) fn rows(&self) -> impl Iterator<Item = &Row> {
        self.rows.values()
    }
    pub(super) fn ids(&self) -> Vec<String> {
        self.rows.keys().cloned().collect()
    }
    pub(super) fn put(&mut self, row: Row) {
        self.known.clear();
        self.rows.insert(row.id.clone(), row);
    }

    /// The properties of a type with those that it inherits. Two types on one
    /// way up cannot define the same name.
    pub(super) fn effective(&mut self, id: &str) -> Result<Rc<Properties>> {
        Ok(self.resolve(id, &mut Vec::new())?.properties)
    }

    fn resolve(&mut self, id: &str, path: &mut Vec<String>) -> Result<Known> {
        if path.iter().any(|below| below == id) {
            return Err(invalid(format!("Component type {id} would extend itself.")));
        }
        let known = self.known.get(id);
        if path.len() + known.map_or(0, |known| known.height) > MAX_DEPTH {
            return Err(quota(format!(
                "The component type hierarchy may be at most {MAX_DEPTH} deep."
            )));
        }
        if let Some(known) = known {
            return Ok(known.clone());
        }
        let row = self.rows.get(id).ok_or_else(|| {
            invalid(format!(
                "Component type {id} does not exist in the workspace."
            ))
        })?;
        let origin = Rc::<str>::from(id);
        let mut properties = Properties::new();
        for (name, definition) in fields(&row.document, "propertyDefinitions")
            .into_iter()
            .flatten()
        {
            let property = Property {
                definition: Rc::new(object(definition)?.clone()),
                inherited: false,
                origin: origin.clone(),
            };
            properties.insert(name.clone(), property);
        }
        let parents = items(&row.document, "extendsFrom").to_vec();
        let mut height = 0;
        path.push(id.into());
        for parent in &parents {
            let parent = self.resolve(word(parent), path)?;
            height = height.max(parent.height + 1);
            inherit(&mut properties, &parent.properties)?;
        }
        path.pop();
        if properties.len() > MAX_PROPERTIES {
            return Err(too_many_properties());
        }
        let known = Known {
            properties: Rc::new(properties),
            height,
        };
        self.known.insert(id.into(), known.clone());
        Ok(known)
    }
}

fn inherit(own: &mut Properties, parent: &Properties) -> Checked {
    for (name, property) in parent {
        if let Some(have) = own.get(name)
            && have.origin != property.origin
        {
            return Err(invalid(format!(
                "Property {name} of component type {} is also defined by {}.",
                have.origin, property.origin
            )));
        }
        let property = Property {
            inherited: true,
            ..property.clone()
        };
        own.insert(name.clone(), property);
    }
    Ok(())
}

fn too_many_properties() -> Failure {
    quota(format!(
        "A component type may have at most {MAX_PROPERTIES} properties."
    ))
}

/// Check the property definitions of a request.
pub(super) fn check_definitions(input: &Fields) -> Result<Raw> {
    let Some(definitions) = fields(input, "propertyDefinitions") else {
        return Ok(Raw::Object(Fields::new()));
    };
    if definitions.len() > MAX_PROPERTIES {
        return Err(too_many_properties());
    }
    for (name, definition) in definitions {
        check_definition(object(definition)?, &format!("propertyDefinitions.{name}"))?;
    }
    Ok(Raw::Object(definitions.clone()))
}

fn check_definition(definition: &Fields, at: &str) -> Checked {
    if flag(definition, "isTimeSeries") {
        return Err(invalid(format!(
            "{at}: time-series properties are not supported by the simulator."
        )));
    }
    let Some(data_type) = fields(definition, "dataType") else {
        return Err(invalid(format!("{at}.dataType is required.")));
    };
    values::check_type(data_type, &format!("{at}.dataType"), 0)?;
    if let Some(value) = definition.get("defaultValue") {
        let at = format!("{at}.defaultValue");
        Type::of(data_type).check(value, &at, &mut Vec::new())?;
    }
    plain(
        text(definition, "displayName"),
        &format!("{at}.displayName"),
    )?;
    let at = format!("{at}.configuration");
    for (key, value) in fields(definition, "configuration").into_iter().flatten() {
        plain(&format!("{key}{}", word(value)), &at)?;
    }
    Ok(())
}

/// Check the parents that a request gives to a component type.
pub(super) fn check_parents(input: &Fields) -> Result<Raw> {
    let parents = items(input, "extendsFrom");
    if parents.len() > MAX_PARENTS {
        return Err(quota(format!(
            "A component type may extend at most {MAX_PARENTS} component types."
        )));
    }
    let mut seen = BTreeSet::new();
    for id in parents.iter().map(word) {
        if !seen.insert(id) {
            return Err(invalid(format!("extendsFrom names {id} twice.")));
        }
    }
    Ok(Raw::Array(parents.to_vec()))
}

#[cfg(test)]
mod tests {
    use super::*;
    use tenka_sim_aws_catalog::raw::json_object;

    fn row(id: &str, document: &str) -> Row {
        Row {
            service: MODEL.into(),
            region: String::new(),
            kind: "componentType".into(),
            parent: "w".into(),
            id: id.into(),
            name: id.into(),
            arn: id.into(),
            document: json_object(document.as_bytes()).unwrap(),
            tags: BTreeMap::new(),
            seq: 0,
            generation: 0,
        }
    }
    fn refusal(types: &mut Types, id: &str) -> String {
        let resolved = types.effective(id);
        resolved.map_or_else(|failure| failure.fault.message, |_| String::new())
    }

    // Ten types on every level, each with all ten of the next as parents:
    // without shared results this takes 10^10 steps.
    #[test]
    fn shared_ancestors_are_resolved_once_and_still_count_for_the_depth() {
        let level = |level: usize| {
            (0..10).map(move |index| {
                let parents = (0..10).map(|parent| format!("\"{}.{parent}\"", level + 1));
                let parents = parents.collect::<Vec<_>>().join(",");
                let parents = if level == 11 { String::new() } else { parents };
                row(
                    &format!("{level}.{index}"),
                    &format!(
                        r#"{{"extendsFrom":[{parents}],"propertyDefinitions":{{"p{level}-{index}":{{}}}}}}"#
                    ),
                )
            })
        };
        let mut types = Types::new((0..12).flat_map(level));
        let top = types.effective("1.0").map(|properties| properties.len());
        assert_eq!(top.ok(), Some(101));
        let deep = "The component type hierarchy may be at most 10 deep.";
        assert_eq!(refusal(&mut types, "0.0"), deep);
    }

    #[test]
    fn a_name_from_one_type_may_arrive_twice_but_not_from_two() {
        let definition = r#""propertyDefinitions":{"a":{}}"#;
        let mut types = Types::new([
            row("root", &format!("{{{definition}}}")),
            row("left", r#"{"extendsFrom":["root"]}"#),
            row("right", r#"{"extendsFrom":["root"]}"#),
            row("both", r#"{"extendsFrom":["left","right"]}"#),
            row(
                "again",
                &format!(r#"{{"extendsFrom":["both"],{definition}}}"#),
            ),
            row("loop", r#"{"extendsFrom":["pool"]}"#),
            row("pool", r#"{"extendsFrom":["loop"]}"#),
        ]);
        assert_eq!(refusal(&mut types, "both"), "");
        assert_eq!(
            refusal(&mut types, "again"),
            "Property a of component type again is also defined by root."
        );
        assert_eq!(
            refusal(&mut types, "loop"),
            "Component type loop would extend itself."
        );
    }
}
