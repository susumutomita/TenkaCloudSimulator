//! The pinned part of an official swagger specification, without its texts.
use super::value::same;
use regex::Regex;
use serde::Deserialize;
use serde_json::Value;
use std::{
    collections::{BTreeMap, BTreeSet},
    sync::OnceLock,
};

#[derive(Debug, Default, Deserialize)]
#[serde(untagged)]
pub(super) enum Additional {
    #[default]
    Absent,
    Open(bool),
    Of(Box<Schema>),
}

#[derive(Debug, Default, Deserialize)]
#[serde(default, rename_all = "camelCase")]
pub(super) struct Schema {
    #[serde(rename = "$ref")]
    pub reference: String,
    #[serde(rename = "type")]
    pub kind: String,
    pub format: String,
    #[serde(rename = "enum")]
    pub values: Vec<Value>,
    pub pattern: String,
    pub min_length: Option<usize>,
    pub max_length: Option<usize>,
    pub minimum: Option<f64>,
    pub maximum: Option<f64>,
    pub exclusive_minimum: bool,
    pub exclusive_maximum: bool,
    pub min_items: Option<usize>,
    pub max_items: Option<usize>,
    pub read_only: bool,
    #[serde(rename = "x-ms-secret")]
    pub secret: bool,
    #[serde(rename = "x-ms-mutability")]
    mutability: Vec<String>,
    #[serde(rename = "x-nullable")]
    pub nullable: bool,
    required: Vec<String>,
    pub items: Option<Box<Schema>>,
    #[serde(rename = "additionalProperties")]
    pub additional: Additional,
    properties: BTreeMap<String, Schema>,
    pub all_of: Vec<Schema>,
    pub discriminator: String,
    #[serde(rename = "x-subtypes")]
    pub subtypes: BTreeMap<String, String>,
    #[serde(skip)]
    compiled: OnceLock<Regex>,
}

impl Schema {
    pub fn named(definition: &str) -> Self {
        Self {
            reference: definition.to_owned(),
            ..Self::default()
        }
    }

    pub fn matches(&self, text: &str) -> bool {
        self.pattern.is_empty() || matches(&self.compiled, &self.pattern, text)
    }

    fn mutable(&self, when: &str) -> bool {
        self.mutability.iter().any(|m| m == when)
    }

    /// Whether the member is accepted but never returned.
    pub fn write_only(&self) -> bool {
        !self.mutability.is_empty() && !self.mutable("read")
    }

    /// Whether the member can be set only for a new resource.
    pub fn create_only(&self) -> bool {
        self.mutable("create") && !self.mutable("update")
    }

    fn unwritable(&self) -> bool {
        self.read_only
            || !self.mutability.is_empty() && !self.mutable("create") && !self.mutable("update")
    }
}

#[derive(Clone, Debug, Default, Deserialize)]
#[serde(default, rename_all = "camelCase")]
pub(super) struct Parameter {
    pub name: String,
    /// `path`, `query`, `header` or `body`.
    #[serde(rename = "in")]
    pub place: String,
    pub required: bool,
    #[serde(rename = "type")]
    pub kind: String,
    pub format: String,
    #[serde(rename = "enum")]
    pub values: Vec<Value>,
    pub pattern: String,
    pub min_length: Option<usize>,
    pub max_length: Option<usize>,
    pub minimum: Option<f64>,
    pub maximum: Option<f64>,
    pub schema: String,
    #[serde(skip)]
    compiled: OnceLock<Regex>,
}

impl Parameter {
    pub fn matches(&self, text: &str) -> bool {
        self.pattern.is_empty() || matches(&self.compiled, &self.pattern, text)
    }
}

#[derive(Clone, Debug, Default, Deserialize)]
#[serde(default, rename_all = "camelCase")]
pub(super) struct Pageable {
    pub next_link_name: String,
    pub item_name: String,
}

#[derive(Clone, Debug, Default, Deserialize)]
#[serde(default, rename_all = "camelCase")]
pub(super) struct Operation {
    pub method: String,
    pub path: String,
    pub parameters: Vec<Parameter>,
    /// The definition of each answer by its status, empty without a body.
    pub responses: BTreeMap<String, String>,
    pub pageable: Option<Pageable>,
}

impl Operation {
    /// The definition of the answer with HTTP 200.
    pub fn answer(&self) -> &str {
        self.responses.get("200").map_or("", String::as_str)
    }

    pub fn responds(&self, status: &str) -> bool {
        self.responses.contains_key(status)
    }

    /// This operation for one value of a variable type segment, such as
    /// `{recordType}`, and the number of official values.
    pub fn for_type(&self, variable: &str, name: &str) -> Option<(Self, usize)> {
        let mut own = self.clone();
        let at = own
            .parameters
            .iter()
            .position(|p| p.place == "path" && p.name == variable)?;
        let parameter = own.parameters.remove(at);
        parameter
            .values
            .iter()
            .any(|v| v.as_str().is_some_and(|v| same(v, name)))
            .then(|| {
                own.path = own.path.replacen(&format!("{{{variable}}}"), name, 1);
                (own, parameter.values.len())
            })
    }
}

/// The official binding of any operation, reviewed or not.
#[derive(Debug, Deserialize)]
pub(super) struct Route {
    pub method: String,
    pub path: String,
    /// The variables that stand for more than one segment.
    #[serde(default)]
    pub multi: Vec<String>,
}

#[derive(Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(super) struct Model {
    pub routes: BTreeMap<String, Route>,
    pub operations: BTreeMap<String, Operation>,
    pub definitions: BTreeMap<String, Schema>,
}

/// The members of an object definition together with those that it inherits.
#[derive(Default)]
pub(super) struct View<'a> {
    pub properties: BTreeMap<&'a str, &'a Schema>,
    pub required: BTreeSet<&'a str>,
}

impl Model {
    /// The definition that a reference stands for.
    pub fn resolve<'a>(&'a self, mut s: &'a Schema) -> Option<&'a Schema> {
        for _ in 0..32 {
            if s.reference.is_empty() {
                break;
            }
            s = self.definitions.get(&s.reference)?;
        }
        Some(s)
    }

    pub fn merged<'a>(&'a self, s: &'a Schema) -> View<'a> {
        let mut view = View::default();
        self.visit(s, 0, &mut view);
        view
    }

    fn visit<'a>(&'a self, s: &'a Schema, depth: usize, view: &mut View<'a>) {
        let Some(s) = self.resolve(s).filter(|_| depth <= 16) else {
            return;
        };
        for parent in &s.all_of {
            self.visit(parent, depth + 1, view);
        }
        view.properties
            .extend(s.properties.iter().map(|(k, p)| (k.as_str(), p)));
        view.required.extend(s.required.iter().map(String::as_str));
    }

    /// The members of a named definition.
    pub fn view(&self, definition: &str) -> View<'_> {
        self.definitions
            .get(definition)
            .map(|s| self.merged(s))
            .unwrap_or_default()
    }

    pub fn is_object(&self, s: &Schema) -> bool {
        let Some(s) = self.resolve(s) else {
            return false;
        };
        s.kind == "object"
            || !s.properties.is_empty()
            || matches!(s.additional, Additional::Open(true) | Additional::Of(_))
            || s.all_of.iter().any(|parent| self.is_object(parent))
    }

    /// Whether clients can never set the member.
    pub fn read_only(&self, member: &Schema) -> bool {
        member.unwritable() || self.resolve(member).is_some_and(|s| s.read_only)
    }

    /// The members of an object, with those of the subtype that its
    /// discriminator names. None for a subtype that is not official.
    pub fn members<'a>(&'a self, s: &'a Schema, kind: Option<&str>) -> Option<View<'a>> {
        match kind.filter(|_| !s.discriminator.is_empty() && !s.subtypes.is_empty()) {
            None => Some(self.merged(s)),
            Some(kind) => {
                let (_, sub) = s.subtypes.iter().find(|(key, _)| same(key, kind))?;
                Some(self.view(sub))
            }
        }
    }
}

fn matches(compiled: &OnceLock<Regex>, pattern: &str, text: &str) -> bool {
    compiled
        .get_or_init(|| Regex::new(&translated(pattern)).expect("official pattern"))
        .is_match(text)
}

/// The word class of .NET, which the official patterns mean, is wider than
/// that of other expressions. The one pattern with a lookahead says that no
/// hyphen follows a hyphen; its lengths stand in minLength and maxLength.
fn translated(pattern: &str) -> String {
    if pattern == "^[a-z0-9]([a-z0-9]|(-(?!-))){1,61}[a-z0-9]$" {
        return "^[a-z0-9]+(-[a-z0-9]+)*$".into();
    }
    pattern.replace(r"\w", r"[\p{L}\p{Mn}\p{Nd}\p{Pc}]")
}

#[test]
fn official_patterns_compile_with_the_wide_word_class() {
    let word = Regex::new(&translated(r"^[-\w\._\(\)]+$")).unwrap();
    assert!(word.is_match("グループ-1_(a)") && !word.is_match("a b"));
    let hyphens = Regex::new(&translated("^[a-z0-9]([a-z0-9]|(-(?!-))){1,61}[a-z0-9]$")).unwrap();
    assert!(hyphens.is_match("a-b") && !hyphens.is_match("a--b") && !hyphens.is_match("-a"));
}
