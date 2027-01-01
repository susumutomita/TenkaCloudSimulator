//! The reviewed part of an official discovery document, without its texts.
use serde::Deserialize;
use std::collections::BTreeMap;

#[derive(Debug, Default, Deserialize)]
#[serde(default, rename_all = "camelCase")]
pub(super) struct Property {
    #[serde(rename = "type")]
    pub kind: String,
    pub format: String,
    #[serde(rename = "enum")]
    pub values: Vec<String>,
    #[serde(rename = "$ref")]
    pub reference: String,
    pub read_only: bool,
    pub required: bool,
    pub required_by: Vec<String>,
    pub default: String,
    pub items: Option<Box<Property>>,
    #[serde(rename = "additionalProperties")]
    pub additional: Option<Box<Property>>,
    pub properties: Option<BTreeMap<String, Property>>,
}

impl Property {
    pub fn property(&self, name: &str) -> Option<&Property> {
        self.properties.as_ref()?.get(name)
    }

    pub fn all(&self) -> impl Iterator<Item = (&str, &Property)> {
        self.properties
            .iter()
            .flatten()
            .map(|(name, p)| (name.as_str(), p))
    }

    /// The fields that hold a list of resources of this schema.
    pub fn lists<'a>(&'a self, schema: &'a str) -> impl Iterator<Item = &'a str> {
        self.all()
            .filter(move |(_, p)| {
                p.kind == "array" && p.items.as_ref().is_some_and(|i| i.reference == schema)
            })
            .map(|(name, _)| name)
    }

    pub fn required_for(&self, method: &str) -> bool {
        self.required || self.required_by.iter().any(|id| id == method)
    }
}

#[derive(Debug, Default, Deserialize)]
#[serde(default)]
pub(super) struct Parameter {
    #[serde(rename = "type")]
    pub kind: String,
    pub location: String,
    pub required: bool,
    pub repeated: bool,
    #[serde(rename = "enum")]
    pub values: Vec<String>,
}

#[derive(Debug, Default, Deserialize)]
#[serde(default, rename_all = "camelCase")]
pub(super) struct Method {
    pub http_method: String,
    path: String,
    flat_path: String,
    pub parameters: BTreeMap<String, Parameter>,
    pub request: String,
    pub response: String,
}

impl Method {
    /// Some official methods have only a `path`.
    pub fn flat(&self) -> &str {
        if self.flat_path.is_empty() {
            &self.path
        } else {
            &self.flat_path
        }
    }
}

/// The official HTTP binding of any method, reviewed or not.
#[derive(Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(super) struct Route {
    pub http_method: String,
    #[serde(default)]
    pub flat_path: String,
}

#[derive(Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(super) struct Model {
    pub name: String,
    pub version: String,
    pub root_url: String,
    #[serde(default)]
    pub service_path: String,
    pub routes: BTreeMap<String, Route>,
    pub methods: BTreeMap<String, Method>,
    pub schemas: BTreeMap<String, Property>,
}

impl Model {
    /// The schema that a reference stands for.
    pub fn resolve<'a>(&'a self, mut p: &'a Property) -> Option<&'a Property> {
        while !p.reference.is_empty() {
            p = self.schemas.get(&p.reference)?;
        }
        Some(p)
    }
}
