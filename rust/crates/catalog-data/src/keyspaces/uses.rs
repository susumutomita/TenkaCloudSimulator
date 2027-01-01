//! Which tables and user-defined types name a user-defined type, and the
//! quotas on that. Every count is taken in the transaction that writes.
use super::{
    SERVICE,
    checks::{object, objects},
    invalid, names, quota,
};
use rusqlite::{Connection, Transaction};
use std::collections::{BTreeMap, BTreeSet};
use tenka_sim_aws_catalog::{
    attach::{fault, text},
    lookup::Lookup,
    raw::Raw,
    references::Result,
    store::{Row, read},
    value::Failure,
};

const PER_REGION: i64 = 256;
const TABLES_PER_TYPE: usize = 100;
const TYPES_PER_TABLE: usize = 50;
const TYPE_LEVELS: usize = 8;
const TYPE_CHILDREN: usize = 10;
const TYPE_PARENTS: usize = 10;

/// The user-defined types that each type of a keyspace names.
type Graph = BTreeMap<String, Vec<String>>;

fn defined(definitions: Option<&Raw>) -> Vec<String> {
    let mut found = Vec::new();
    for definition in objects(definitions) {
        names::references(text(definition, "type"), &mut found);
    }
    found
}

pub fn by_table(table: &Row) -> Vec<String> {
    defined(object(&table.document, "schemaDefinition").and_then(|schema| schema.get("allColumns")))
}

fn by_type(row: &Row) -> Vec<String> {
    defined(row.document.get("fieldDefinitions"))
}

fn room(tx: &Connection, region: &str, kind: &str, what: &str) -> Result<()> {
    let count: i64 = tx
        .query_row(
            "SELECT COUNT(*) FROM aws_catalog_resources WHERE service=?1 AND region=?2 AND kind=?3",
            [SERVICE, region, kind],
            |row| row.get(0),
        )
        .map_err(tenka_sim_aws_catalog::store::Error::from)?;
    if count >= PER_REGION {
        return Err(quota(format!(
            "A Region holds at most {PER_REGION} {what} across all keyspaces."
        ))
        .into());
    }
    Ok(())
}

/// The types of the keyspace. Each of `named` must be one of them.
fn known(tx: &Connection, region: &str, keyspace: &str, named: &[String]) -> Result<Graph> {
    let types = read::list(tx, SERVICE, region, "type", keyspace)?
        .iter()
        .map(|row| (row.name.clone(), by_type(row)))
        .collect::<Graph>();
    match named.iter().find(|name| !types.contains_key(*name)) {
        Some(name) => Err(invalid(format!(
            "The user-defined type {name} does not exist in the keyspace {keyspace}."
        ))
        .into()),
        None => Ok(types),
    }
}

/// Whether a table may name these types, next to the other tables.
pub fn table(tx: &Connection, row: &Row) -> Result<()> {
    let named = by_table(row);
    if named.is_empty() {
        return Ok(());
    }
    known(tx, &row.region, &row.parent, &named)?;
    if named.len() > TYPES_PER_TABLE {
        return Err(quota(format!(
            "A table can reference at most {TYPES_PER_TABLE} user-defined types."
        ))
        .into());
    }
    let others = read::list(tx, SERVICE, &row.region, "table", &row.parent)?
        .iter()
        .filter(|other| other.name != row.name)
        .map(by_table)
        .collect::<Vec<_>>();
    for name in &named {
        if others.iter().filter(|uses| uses.contains(name)).count() >= TABLES_PER_TYPE {
            return Err(quota(format!(
                "At most {TABLES_PER_TYPE} tables can reference the user-defined type {name}."
            ))
            .into());
        }
    }
    Ok(())
}

pub fn new_table(
    _: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    row: &mut Row,
) -> Result<()> {
    room(tx, &row.region, "table", "tables")?;
    table(tx, row)
}

pub fn new_type(_: &mut Lookup<'_, '_, '_, '_>, tx: &Transaction<'_>, row: &mut Row) -> Result<()> {
    room(tx, &row.region, "type", "user-defined types")?;
    let named = by_type(row);
    let types = known(tx, &row.region, &row.parent, &named)?;
    Ok(joins(&types, &row.name, named)?)
}

/// Whether a new type keeps the quotas. An earlier release could store types
/// that name this one before it existed, so their chains may grow with it, or
/// close a circle. A chain that was already too deep does not stop it.
fn joins(before: &Graph, name: &str, named: Vec<String>) -> std::result::Result<(), Failure> {
    if named.len() > TYPE_CHILDREN {
        return Err(quota(format!(
            "A user-defined type can have at most {TYPE_CHILDREN} direct child types."
        )));
    }
    let mut types = before.clone();
    types.insert(name.into(), named.clone());
    let before = levels(before);
    if levels(&types).iter().any(|(other, &depth)| {
        depth > TYPE_LEVELS
            && (*other == name || before.get(other).is_none_or(|&depth| depth <= TYPE_LEVELS))
    }) {
        return Err(quota(format!(
            "User-defined types can be nested at most {TYPE_LEVELS} levels deep."
        )));
    }
    for child in named.iter().map(String::as_str).chain([name]) {
        let others = types
            .iter()
            .filter(|(other, uses)| *other != name && uses.iter().any(|used| used == child))
            .count();
        if others + usize::from(child != name) > TYPE_PARENTS {
            return Err(quota(format!(
                "The user-defined type {child} can have at most {TYPE_PARENTS} direct parent types."
            )));
        }
    }
    Ok(())
}

/// How many types the longest chain from each type has, at most one more than
/// the quota. Each type is visited once. A type on a circle is over the quota.
fn levels(types: &Graph) -> BTreeMap<&str, usize> {
    fn level<'a>(
        types: &'a Graph,
        name: &'a str,
        open: &mut BTreeSet<&'a str>,
        done: &mut BTreeMap<&'a str, usize>,
    ) -> usize {
        if let Some(&depth) = done.get(name) {
            return depth;
        }
        if !open.insert(name) {
            return TYPE_LEVELS;
        }
        let mut deepest = 0;
        for used in types.get(name).into_iter().flatten() {
            if types.contains_key(used) {
                deepest = deepest.max(level(types, used, open, done));
            }
        }
        open.remove(name);
        let depth = (deepest + 1).min(TYPE_LEVELS + 1);
        done.insert(name, depth);
        depth
    }
    let mut done = BTreeMap::new();
    for name in types.keys() {
        level(types, name, &mut BTreeSet::new(), &mut done);
    }
    done
}

/// The names of the tables and of the types that name this type, each in the
/// order of their creation.
pub fn users(
    tx: &Connection,
    region: &str,
    keyspace: &str,
    name: &str,
) -> Result<(Vec<String>, Vec<String>)> {
    let pick = |kind: &str, uses: fn(&Row) -> Vec<String>| -> Result<Vec<String>> {
        Ok(read::list(tx, SERVICE, region, kind, keyspace)?
            .into_iter()
            .filter(|row| uses(row).iter().any(|used| used == name))
            .map(|row| row.name)
            .collect())
    };
    Ok((pick("table", by_table)?, pick("type", by_type)?))
}

pub fn unused_type(
    _: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    row: &mut Row,
) -> Result<()> {
    let (tables, mut parents) = users(tx, &row.region, &row.parent, &row.name)?;
    // An earlier release could store a type that names itself.
    parents.retain(|name| *name != row.name);
    if tables.is_empty() && parents.is_empty() {
        return Ok(());
    }
    Err(fault(
        "conflict",
        "ConflictException",
        format!(
            "The user-defined type {} is used by {} tables and {} types of the keyspace.",
            row.name,
            tables.len(),
            parents.len()
        ),
    )
    .into())
}

#[cfg(test)]
mod tests {
    use super::*;

    fn graph(pairs: &[(&str, &[&str])]) -> Graph {
        pairs
            .iter()
            .map(|(name, uses)| {
                (
                    name.to_string(),
                    uses.iter().map(|u| u.to_string()).collect(),
                )
            })
            .collect()
    }

    #[test]
    fn chains_of_types_end_at_the_quota_and_circles_exceed_it() {
        let chain = (1..=8)
            .map(|i| (format!("t{i}"), vec![format!("t{}", i - 1)]))
            .collect::<Graph>();
        assert_eq!(levels(&chain)["t8"], 8);
        assert!(joins(&chain, "t9", vec!["t7".into()]).is_ok());
        assert!(joins(&chain, "t9", vec!["t8".into()]).is_err());
        // The missing end of the chain makes all of it one level deeper.
        assert!(joins(&chain, "t0", vec![]).is_err());
        let circle = graph(&[("a", &["b"]), ("b", &["a"]), ("c", &[])]);
        assert_eq!(levels(&circle)["a"], 9);
        assert!(joins(&circle, "d", vec!["a".into()]).is_err());
        assert!(joins(&circle, "d", vec!["c".into()]).is_ok());
    }
}
