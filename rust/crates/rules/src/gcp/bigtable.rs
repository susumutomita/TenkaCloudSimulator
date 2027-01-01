//! Bigtable Admin instance and table metadata. The adapter supplies the
//! creation stamp and decoded families, and commits changes with the operation.
use alloc::{collections::BTreeMap, format, string::String};
use serde::{Deserialize, Serialize};

#[derive(Debug, PartialEq, Eq)]
pub enum Error {
    Invalid(String),
    Exhausted(&'static str),
    FailedPrecondition(String),
}

type Result<T> = core::result::Result<T, Error>;

fn same(field: &str, given: &str, path: &str) -> Result<()> {
    if !given.is_empty() && given != path {
        return Err(Error::Invalid(format!(
            "{field} must be {path}, as in the path, or absent."
        )));
    }
    Ok(())
}

fn choose(
    field: &str,
    given: &str,
    default: &'static str,
    other: Option<&'static str>,
) -> Result<&'static str> {
    if given.is_empty() || given.ends_with("_UNSPECIFIED") || given == default {
        return Ok(default);
    }
    if let Some(value) = other {
        if given == value {
            return Ok(value);
        }
        return Err(Error::Invalid(format!(
            "{field} must be {default} or {value}."
        )));
    }
    Err(Error::Invalid(format!("{field} must be {default}.")))
}

// Go converts every underscore followed by a lowercase ASCII letter.
fn mask_fields(mask: &str) -> impl Iterator<Item = (&str, String)> {
    mask.split(',').map(|field| {
        let mut out = String::new();
        let mut chars = field.chars().peekable();
        while let Some(c) = chars.next() {
            if c == '_'
                && let Some(next) = chars.next_if(char::is_ascii_lowercase)
            {
                out.push(next.to_ascii_uppercase());
            } else {
                out.push(c);
            }
        }
        (field, out)
    })
}

fn bad_mask(field: &str) -> Error {
    let short: String = field.chars().take(64).collect();
    Error::Invalid(format!(
        "updateMask must name fields that the simulator changes here; {short:?} is not one."
    ))
}

#[derive(Clone, Default, Deserialize, Serialize)]
#[serde(default, rename_all = "camelCase", deny_unknown_fields)]
pub struct Instance {
    #[serde(skip_serializing_if = "String::is_empty")]
    pub name: String,
    pub display_name: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub state: String,
    #[serde(rename = "type")]
    pub kind: String,
    pub edition: String,
    #[serde(skip_serializing_if = "BTreeMap::is_empty")]
    pub labels: BTreeMap<String, String>,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub create_time: String,
}

/// The adapter supplies Unicode general categories Ll and Lo. Numeric
/// characters correspond to the N group in the Go label expressions.
pub type LabelLetter = fn(char) -> bool;

impl Instance {
    fn accept(mut self, letter: LabelLetter) -> Result<Self> {
        if self.display_name.trim().is_empty() {
            return Err(Error::Invalid("instance.displayName is required.".into()));
        }
        self.kind = choose(
            "instance.type",
            &self.kind,
            "PRODUCTION",
            Some("DEVELOPMENT"),
        )?
        .into();
        self.edition = choose(
            "instance.edition",
            &self.edition,
            "ENTERPRISE",
            Some("ENTERPRISE_PLUS"),
        )?
        .into();
        if self.labels.len() > 64 {
            return Err(Error::Invalid("An instance has at most 64 labels.".into()));
        }
        let valid = |s: &str| {
            s.len() < 128
                && s.chars().count() <= 63
                && s.chars()
                    .all(|c| letter(c) || c.is_numeric() || matches!(c, '_' | '-'))
        };
        for (key, value) in &self.labels {
            if !key.chars().next().is_some_and(letter) || !valid(key) || !valid(value) {
                let short: String = key.chars().take(64).collect();
                return Err(Error::Invalid(format!(
                    "Label {short:?} must have at most 63 lowercase letters, digits, underscores and hyphens in its key and value, less than 128 bytes in each, and a key that begins with a letter."
                )));
            }
        }
        Ok(self)
    }

    /// Prepare the parent record. Cluster and default profile inserts belong
    /// to the same transaction and must succeed before returning a reply.
    pub fn create(
        mut self,
        project: &str,
        parent: &str,
        id: &str,
        cluster_count: usize,
        stamp: String,
        letter: LabelLetter,
    ) -> Result<Self> {
        let path = format!("projects/{project}");
        same("parent", parent, &path)?;
        if !(6..=33).contains(&id.len())
            || !id.as_bytes()[0].is_ascii_lowercase()
            || id.ends_with('-')
            || !id
                .bytes()
                .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
        {
            return Err(Error::Invalid("instanceId must have 6 to 33 lowercase letters, digits and hyphens, begin with a letter and not end with a hyphen.".into()));
        }
        if !self.state.is_empty() || !self.create_time.is_empty() {
            return Err(Error::Invalid(
                "instance.state and instance.createTime are output only.".into(),
            ));
        }
        if cluster_count == 0 {
            return Err(Error::Invalid(
                "clusters must hold at least one cluster.".into(),
            ));
        }
        same(
            "instance.name",
            &self.name,
            &format!("{path}/instances/{id}"),
        )?;
        self.name.clear();
        self.create_time = stamp;
        self.accept(letter)
    }

    pub fn patch(mut self, mask: &str, input: &Self, letter: LabelLetter) -> Result<Self> {
        for (raw, field) in mask_fields(mask) {
            match field.as_str() {
                "displayName" => self.display_name.clone_from(&input.display_name),
                "labels" => self.labels.clone_from(&input.labels),
                "edition" => self.edition.clone_from(&input.edition),
                "type" => {
                    if !input.kind.is_empty() && input.kind != "TYPE_UNSPECIFIED" {
                        self.kind.clone_from(&input.kind)
                    }
                }
                _ => return Err(bad_mask(raw)),
            }
        }
        self.accept(letter)
    }

    pub fn named(mut self, name: String) -> Self {
        self.name = name;
        self.state = "READY".into();
        self
    }
}

/// Family values are passed through after the wire adapter checks GC rules.
#[derive(Clone, Deserialize, Serialize)]
#[serde(
    rename_all = "camelCase",
    deny_unknown_fields,
    bound(deserialize = "F: Deserialize<'de>")
)]
pub struct Table<F> {
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub name: String,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub column_families: BTreeMap<String, F>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub granularity: String,
    #[serde(default, skip_serializing_if = "core::ops::Not::not")]
    pub deletion_protection: bool,
}

impl<F> Table<F> {
    pub fn create(mut self, instance: &str, parent: &str, id: &str) -> Result<Self> {
        same("parent", parent, instance)?;
        if !(1..=50).contains(&id.len()) || id.starts_with(['-', '.']) || !id.bytes().all(id_char) {
            return Err(Error::Invalid("tableId must have 1 to 50 letters, digits, underscores, hyphens and dots and begin with a letter, digit or underscore.".into()));
        }
        same("table.name", &self.name, &format!("{instance}/tables/{id}"))?;
        self.name.clear();
        self.granularity = choose("table.granularity", &self.granularity, "MILLIS", None)?.into();
        for (index, key) in self.column_families.keys().enumerate() {
            if !(1..=64).contains(&key.len()) || !key.bytes().all(id_char) {
                return Err(Error::Invalid("A column family ID must have 1 to 64 letters, digits, hyphens, underscores and dots.".into()));
            }
            if index >= 100 {
                return Err(Error::Exhausted(
                    "The simulator stores at most 100 column families in a table.",
                ));
            }
        }
        Ok(self)
    }

    pub fn patch(mut self, mask: &str, protection: bool) -> Result<Self> {
        for (raw, field) in mask_fields(mask) {
            if field != "deletionProtection" {
                return Err(bad_mask(raw));
            }
        }
        self.deletion_protection = protection;
        Ok(self)
    }

    pub fn view(mut self, name: String, view: &str, listing: bool) -> Result<Self> {
        let selected = if listing {
            choose("view", view, "NAME_ONLY", None)?
        } else {
            choose("view", view, "SCHEMA_VIEW", Some("NAME_ONLY"))?
        };
        self.name = name;
        if selected == "NAME_ONLY" {
            self.column_families.clear();
            self.granularity.clear();
            self.deletion_protection = false;
        }
        Ok(self)
    }

    /// Also check every child table before deleting its instance.
    pub fn deletable(&self, name: &str) -> Result<()> {
        if self.deletion_protection {
            return Err(Error::FailedPrecondition(format!(
                "{name} has deletionProtection. The table, its column families and its instance cannot be deleted until an update turns that off."
            )));
        }
        Ok(())
    }
}

fn id_char(b: u8) -> bool {
    b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-' | b'.')
}
