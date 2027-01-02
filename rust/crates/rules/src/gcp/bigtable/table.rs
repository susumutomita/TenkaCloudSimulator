//! The schema of a table: column families and what is garbage in them.
use super::{
    Result, change, choose, exhausted, exists, is_id_byte, is_short_id, micros, missing,
    precondition, row::Cell, same, seconds,
};
use crate::gcp::rest::{invalid, quoted};
use alloc::{collections::BTreeMap, format, string::String, vec::Vec};
use serde::{Deserialize, Serialize};

/// Bigtable recommends no more.
const MAX_FAMILIES: usize = 100;

/// A table. Its rows are kept apart from it.
#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(default, rename_all = "camelCase")]
pub struct Table {
    #[serde(skip_serializing_if = "String::is_empty")]
    pub name: String,
    #[serde(skip_serializing_if = "BTreeMap::is_empty")]
    pub column_families: BTreeMap<String, Family>,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub granularity: String,
    #[serde(skip_serializing_if = "core::ops::Not::not")]
    pub deletion_protection: bool,
}

#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(default, rename_all = "camelCase")]
pub struct Family {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub gc_rule: Option<GcRule>,
}

/// A garbage collection rule. One without members selects nothing.
#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(default, rename_all = "camelCase")]
pub struct GcRule {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub max_num_versions: Option<i32>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub max_age: Option<Age>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub intersection: Option<GcRules>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub union: Option<GcRules>,
}

#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(default)]
pub struct GcRules {
    pub rules: Vec<GcRule>,
}

/// A duration in microseconds.
#[derive(Clone, Copy, Debug, Deserialize, Serialize)]
#[serde(try_from = "String", into = "String")]
pub struct Age(i64);

impl TryFrom<String> for Age {
    type Error = &'static str;
    fn try_from(text: String) -> core::result::Result<Self, Self::Error> {
        micros(&text).map(Self)
    }
}
impl From<Age> for String {
    fn from(age: Age) -> Self {
        seconds(age.0)
    }
}

impl GcRule {
    fn members(&self) -> usize {
        usize::from(self.max_num_versions.is_some())
            + usize::from(self.max_age.is_some())
            + usize::from(self.intersection.is_some())
            + usize::from(self.union.is_some())
    }

    /// Why the rule is not valid. The rules inside it were checked before.
    pub fn check(&self) -> core::result::Result<(), &'static str> {
        if self.max_num_versions.is_some_and(|n| n < 1) {
            return Err("maxNumVersions must be at least 1.");
        }
        let mut nested = self.intersection.iter().chain(&self.union);
        if nested.clone().any(|list| list.rules.is_empty()) {
            return Err("An intersection or a union must have rules.");
        }
        if self.members() > 1
            || nested.any(|list| list.rules.iter().any(|rule| rule.members() == 0))
        {
            return Err(
                "A gcRule must have one of maxNumVersions, maxAge, intersection and union.",
            );
        }
        Ok(())
    }

    /// Whether a cell is garbage; newer is the number of later versions.
    fn selects(&self, newer: usize, stamp: i64, now: i64) -> bool {
        let one = |rule: &Self| rule.selects(newer, stamp, now);
        if let Some(most) = self.max_num_versions {
            return usize::try_from(most).is_ok_and(|most| newer >= most);
        }
        if let Some(Age(age)) = self.max_age {
            return stamp < now - age;
        }
        if let Some(all) = &self.intersection {
            return all.rules.iter().all(one);
        }
        self.union
            .as_ref()
            .is_some_and(|any| any.rules.iter().any(one))
    }
}

/// A change of the column families of a table.
#[derive(Clone, Debug, Default, Deserialize)]
#[serde(default, rename_all = "camelCase")]
pub struct Modification {
    pub id: String,
    pub update_mask: String,
    pub create: Option<Family>,
    pub update: Option<Family>,
    pub drop: Option<bool>,
}

impl Table {
    /// A new table with the full name path, whose ID is the last part of it.
    pub fn create(self, path: &str) -> Result<Self> {
        let id = path.split_once("/tables/").map_or("", |(_, id)| id);
        if !is_short_id(id) {
            return Err(invalid(
                "tableId must have 1 to 50 letters, digits, underscores, hyphens and dots and begin with a letter, digit or underscore.",
            ));
        }
        same("table.name", &self.name, path)?;
        let mut created = Self {
            granularity: choose("table.granularity", &self.granularity, &["MILLIS"])?.into(),
            deletion_protection: self.deletion_protection,
            ..Self::default()
        };
        for (id, family) in self.column_families {
            created.add_family(id, family)?;
        }
        Ok(created)
    }

    fn add_family(&mut self, id: String, family: Family) -> Result<()> {
        if !(1..=64).contains(&id.len()) || !id.bytes().all(is_id_byte) {
            return Err(invalid(
                "A column family ID must have 1 to 64 letters, digits, hyphens, underscores and dots.",
            ));
        }
        if self.column_families.contains_key(&id) {
            return Err(exists(&format!("Column family {id}")));
        }
        if self.column_families.len() >= MAX_FAMILIES {
            return Err(exhausted(format!(
                "The simulator stores at most {MAX_FAMILIES} column families in a table."
            )));
        }
        self.column_families.insert(id, family);
        Ok(())
    }

    /// Refuses a column family that the table does not have.
    pub(super) fn family(&self, id: &str) -> Result<()> {
        if self.column_families.contains_key(id) {
            return Ok(());
        }
        Err(missing(&format!("Column family {}", quoted(id, 64))))
    }

    /// Refuses what deletionProtection prohibits.
    pub fn deletable(&self, name: &str) -> Result<()> {
        if !self.deletion_protection {
            return Ok(());
        }
        Err(precondition(format!(
            "{name} has deletionProtection. The table, its column families and its instance cannot be deleted until an update turns that off."
        )))
    }

    pub fn patch(mut self, mask: &str, given: &Self) -> Result<Self> {
        change(mask, |field| {
            let known = field == "deletionProtection";
            if known {
                self.deletion_protection = given.deletion_protection;
            }
            known
        })?;
        Ok(self)
    }

    /// Makes the changes in their order, or none. It returns the families whose
    /// cells must go.
    pub fn modify(mut self, name: &str, changes: Vec<Modification>) -> Result<(Self, Vec<String>)> {
        let mut dropped = Vec::new();
        for one in changes {
            let (create, update) = match (one.create, one.update, one.drop) {
                (create @ Some(_), None, None) => (create, None),
                (None, update @ Some(_), None) => (None, update),
                (None, None, Some(true)) => (None, None),
                _ => {
                    return Err(invalid(
                        "Each modification must have one of create, update and drop, and drop must be true.",
                    ));
                }
            };
            if let Some(family) = create {
                self.add_family(one.id, family)?;
                continue;
            }
            self.family(&one.id)?;
            if let Some(family) = update {
                if !one.update_mask.is_empty() {
                    change(&one.update_mask, |field| field == "gcRule")?;
                }
                self.column_families.insert(one.id, family);
                continue;
            }
            self.deletable(name)?;
            self.column_families.remove(&one.id);
            dropped.push(one.id);
        }
        Ok((self, dropped))
    }

    pub fn check_modifications(count: usize) -> Result<()> {
        if (1..=2 * MAX_FAMILIES).contains(&count) {
            return Ok(());
        }
        Err(invalid(format!(
            "modifications must hold 1 to {} modifications.",
            2 * MAX_FAMILIES
        )))
    }

    /// The cells of a row that no garbage collection rule selects. Bigtable
    /// collects them within about a week; here they are never read.
    pub fn live(&self, cells: Vec<Cell>, now: i64) -> Vec<Cell> {
        let mut newer = 0; // versions of the same column before this one
        let kept: Vec<bool> = cells
            .iter()
            .enumerate()
            .map(|(i, cell)| {
                let again = i > 0 && cell.same_column(&cells[i - 1]);
                newer = if again { newer + 1 } else { 0 };
                let family = self.column_families.get(&*cell.family);
                let rule = family.and_then(|f| f.gc_rule.as_ref());
                !rule.is_some_and(|rule| rule.selects(newer, cell.stamp, now))
            })
            .collect();
        let pairs = cells.into_iter().zip(kept);
        pairs
            .filter_map(|(cell, kept)| kept.then_some(cell))
            .collect()
    }

    pub fn named(mut self, name: String) -> Self {
        self.name = name;
        self
    }
}
