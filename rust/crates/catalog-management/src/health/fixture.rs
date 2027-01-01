//! Strict, bounded operator input. There is no customer write API or database.
use super::{Error, Result, digest};
use regex::Regex;
use serde::{
    Deserialize, Serialize,
    de::{self, MapAccess, Visitor},
};
use std::{
    collections::{BTreeMap, BTreeSet},
    fmt,
    sync::LazyLock,
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

pub(super) const CATEGORIES: [&str; 3] = ["issue", "accountNotification", "scheduledChange"];
const INVALID: Error = Error::InvalidFixture;
type Metadata = BTreeMap<String, String>;
fn metadata<'de, D: serde::Deserializer<'de>>(d: D) -> std::result::Result<Metadata, D::Error> {
    struct Unique;
    impl<'de> Visitor<'de> for Unique {
        type Value = Metadata;
        fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
            f.write_str("unique metadata keys")
        }
        fn visit_map<M: MapAccess<'de>>(
            self,
            mut map: M,
        ) -> std::result::Result<Metadata, M::Error> {
            let mut result = Metadata::new();
            while let Some((k, v)) = map.next_entry()? {
                if result.insert(k, v).is_some() {
                    return Err(de::Error::custom("duplicate metadata key"));
                }
            }
            Ok(result)
        }
    }
    d.deserialize_map(Unique)
}
fn valid_metadata(m: &Metadata, max: usize) -> bool {
    m.len() <= 20
        && m.iter()
            .all(|(k, v)| !k.is_empty() && k.chars().count() <= max && v.chars().count() <= max)
}
fn account(id: &str) -> bool {
    id.len() == 12 && id.bytes().all(|b| b.is_ascii_digit())
}
fn identifier(s: &str) -> bool {
    !s.is_empty()
        && s.bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-'))
}
fn millis(s: &str) -> Result<i64> {
    let stamp = OffsetDateTime::parse(s, &Rfc3339).map_err(|_| INVALID)?;
    Ok(stamp.unix_timestamp_nanos().div_euclid(1_000_000) as i64)
}

#[derive(Deserialize, Serialize, Default)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
struct File {
    event_types: Option<Vec<Kind>>,
    events: Option<Vec<Event>>,
    #[serde(skip)]
    pub(super) digest: String,
}
#[derive(Deserialize, Serialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub(super) struct Kind {
    pub service: String,
    pub code: String,
    pub category: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub actionability: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub personas: Vec<String>,
}
#[derive(Deserialize, Serialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub(super) struct Event {
    pub arn: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub availability_zone: String,
    start_time: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    end_time: String,
    last_updated_time: String,
    pub event_scope_code: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub affected_accounts: Vec<String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub description: String,
    #[serde(
        default,
        deserialize_with = "metadata",
        skip_serializing_if = "Metadata::is_empty"
    )]
    pub metadata: Metadata,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub entities: Vec<Entity>,
    #[serde(skip)]
    pub region: String,
    #[serde(skip)]
    pub kind: usize,
    #[serde(skip)]
    pub start: i64,
    #[serde(skip)]
    pub end: Option<i64>,
    #[serde(skip)]
    pub updated: i64,
}
#[derive(Deserialize, Serialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub(super) struct Entity {
    pub entity_value: String,
    pub aws_account_id: String,
    pub status_code: String,
    last_updated_time: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub entity_url: String,
    #[serde(
        default,
        deserialize_with = "metadata",
        skip_serializing_if = "Metadata::is_empty"
    )]
    pub metadata: Metadata,
    #[serde(skip)]
    pub arn: String,
    #[serde(skip)]
    pub updated: i64,
}

#[derive(Default)]
pub struct Catalog(File);
impl Catalog {
    pub(super) fn digest(&self) -> &str {
        &self.0.digest
    }
    pub(super) fn kinds(&self) -> &[Kind] {
        self.0.event_types.as_deref().unwrap_or_default()
    }
    pub(super) fn events(&self) -> &[Event] {
        self.0.events.as_deref().unwrap_or_default()
    }
    /// Called once with bytes from the CLI's regular-file reader, before serving.
    pub fn load(bytes: &[u8], regions: &[&str]) -> Result<Self> {
        if bytes.len() > 1 << 20 || bytes.iter().find(|b| !b.is_ascii_whitespace()) != Some(&b'{') {
            return Err(INVALID);
        }
        // Serde also accepts positional arrays for structs. The operator
        // document permits only named members, including nested entities.
        let shape: serde_json::Value = serde_json::from_slice(bytes).map_err(|_| INVALID)?;
        for group in ["eventTypes", "events"] {
            if let Some(entries) = shape[group].as_array() {
                for item in entries {
                    if !item.is_object()
                        || item["entities"]
                            .as_array()
                            .is_some_and(|entities| entities.iter().any(|e| !e.is_object()))
                    {
                        return Err(INVALID);
                    }
                }
            }
        }
        drop(shape);
        let mut c = Self(serde_json::from_slice(bytes).map_err(|_| INVALID)?);
        if c.kinds().len() > 100 || c.events().len() > 500 {
            return Err(INVALID);
        }
        let mut kinds = BTreeMap::new();
        for (i, k) in c.kinds().iter().enumerate() {
            let mut seen = BTreeSet::new();
            if !(2..=30).contains(&k.service.len())
                || !identifier(&k.service)
                || !(3..=100).contains(&k.code.len())
                || !identifier(&k.code)
                || !CATEGORIES.contains(&k.category.as_str())
                || !matches!(
                    k.actionability.as_str(),
                    "" | "ACTION_REQUIRED" | "ACTION_MAY_BE_REQUIRED" | "INFORMATIONAL"
                )
                || k.personas.iter().any(|p| {
                    !matches!(p.as_str(), "OPERATIONS" | "SECURITY" | "BILLING") || !seen.insert(p)
                })
                || kinds
                    .insert(k.code.clone(), (i, k.service.clone()))
                    .is_some()
            {
                return Err(INVALID);
            }
        }
        let mut arns = BTreeSet::new();
        for event in c.0.events.iter_mut().flatten() {
            if !arns.insert(event.arn.clone()) {
                return Err(INVALID);
            }
            event.prepare(regions, &kinds)?;
        }
        c.0.digest = digest(&super::encoded(&c.0)?, 8);
        Ok(c)
    }
}

impl Event {
    fn prepare(
        &mut self,
        regions: &[&str],
        kinds: &BTreeMap<String, (usize, String)>,
    ) -> Result<()> {
        static ZONE: LazyLock<Regex> =
            LazyLock::new(|| Regex::new("^[a-z]{2}-[0-9a-z-]{4,16}$").unwrap());
        let (region, path) = self
            .arn
            .strip_prefix("arn:aws:health:")
            .and_then(|s| s.split_once("::event/"))
            .ok_or(INVALID)?;
        let mut segments = path.split('/');
        let service = segments.next().ok_or(INVALID)?;
        let code = segments.next().ok_or(INVALID)?;
        let (idx, expected) = kinds.get(code).ok_or(INVALID)?;
        if self.arn.len() > 1600
            || !regions.contains(&region)
            || !(2..=25).contains(&region.len())
            || service != expected
            || !segments.next().is_some_and(identifier)
            || segments.next().is_some()
        {
            return Err(INVALID);
        }
        self.kind = *idx;
        self.region = region.into();
        let zone = &self.availability_zone;
        if !zone.is_empty()
            && (!ZONE.is_match(zone) || !zone.starts_with(region) || zone.len() <= region.len())
        {
            return Err(INVALID);
        }
        self.start = millis(&self.start_time)?;
        self.updated = millis(&self.last_updated_time)?;
        if !self.end_time.is_empty() {
            let end = millis(&self.end_time)?;
            if end <= self.start {
                return Err(INVALID);
            }
            self.end = Some(end);
        }
        let mut ids = BTreeSet::new();
        match self.event_scope_code.as_str() {
            "PUBLIC" if self.affected_accounts.is_empty() => (),
            "ACCOUNT_SPECIFIC"
                if (1..=100).contains(&self.affected_accounts.len())
                    && self
                        .affected_accounts
                        .iter()
                        .all(|a| account(a) && ids.insert(a)) => {}
            _ => return Err(INVALID),
        }
        if self.description.chars().count() > 10000
            || !valid_metadata(&self.metadata, 32766)
            || self.entities.len() > 100
        {
            return Err(INVALID);
        }
        let mut seen = BTreeSet::new();
        for ent in &mut self.entities {
            let id = &ent.aws_account_id;
            let value = &ent.entity_value;
            if !account(id)
                || (!ids.is_empty() && !ids.contains(id))
                || !(1..=1224).contains(&value.chars().count())
                || !seen.insert((id, value))
                || !matches!(
                    ent.status_code.as_str(),
                    "IMPAIRED" | "UNIMPAIRED" | "UNKNOWN" | "PENDING" | "RESOLVED"
                )
                || ent.entity_url.len() > 2048
                || !valid_metadata(&ent.metadata, 1024)
            {
                return Err(INVALID);
            }
            ent.updated = millis(&ent.last_updated_time)?;
            let suffix = digest(&format!("{}\0{id}\0{value}", self.arn), 16);
            ent.arn = format!("arn:aws:health:{region}:{id}:entity/{suffix}");
        }
        Ok(())
    }
}
