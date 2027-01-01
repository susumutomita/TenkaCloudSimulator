//! The rows of the system tables, one resource after the other.
use super::{
    Backend, QUICK, clock,
    encoding::Part,
    read::{Visit, Way},
    record::{Cell, Record},
    system,
    table::{Role, Table},
    types::{Shape, Type},
    value::random_uuid,
    wire::{Cause, Refusal},
    work::Work,
};
use crate::keyspaces::{
    SERVICE,
    checks::{SYSTEM, object, objects},
};
use rusqlite::{Connection, Transaction};
use sha2::{Digest, Sha256};
use std::{cmp::Ordering, sync::Arc};
use tenka_sim_aws_catalog::{
    attach::text,
    raw::Raw,
    store::{Error, read},
};

/// The CQL that the simulator speaks.
pub const VERSION: &str = "3.4.4";
/// What makes drivers read `system_schema` as Amazon Keyspaces has it.
const RELEASE: &str = "3.11.2";

/// The resources that a system table shows.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Kind {
    Node,
    Keyspace,
    Table,
    Type,
}
#[derive(Clone, Copy, Debug)]
pub enum View {
    Local,
    Keyspaces,
    Tables,
    TablesWithState,
    Columns,
    Types,
}
#[derive(Clone, Copy, Debug)]
pub struct System {
    /// None for a table that has no rows.
    pub kind: Option<Kind>,
    pub view: View,
}

/// A value of a computed row.
#[derive(Clone)]
enum Native {
    Null,
    Text(String),
    Bytes(Vec<u8>),
    Flag(bool),
    Whole(i64),
    Real(f64),
    Texts(Vec<String>),
}
fn said(text: &str) -> Native {
    Native::Text(text.into())
}
fn pair(name: &str, value: &str) -> Native {
    Native::Texts(vec![name.into(), value.into()])
}
impl Native {
    fn encode(&self, of: &Type) -> Part {
        Some(match self {
            Self::Null => return None,
            Self::Text(text) => text.as_bytes().to_vec(),
            Self::Bytes(bytes) => bytes.clone(),
            Self::Flag(flag) => vec![u8::from(*flag)],
            Self::Whole(number) => {
                let width = match of.shape {
                    Shape::Scalar(scalar) => scalar.width(),
                    _ => 8,
                };
                number.to_be_bytes()[8 - width..].to_vec()
            }
            Self::Real(number) => number.to_be_bytes().to_vec(),
            Self::Texts(texts) => {
                let parts = texts.iter().map(|text| Some(text.as_bytes()));
                // The check sorts a set or a map.
                let joined = of.join(&parts.collect::<Vec<_>>());
                return of.check(Some(&joined)).ok().flatten();
            }
        })
    }
}

/// The same UUID for the same words.
fn stable(words: &[&str]) -> Native {
    let hash = Sha256::digest(format!("{}\n", words.join(" ")));
    let mut id = [0; 16];
    id.copy_from_slice(&hash[..16]);
    Native::Bytes(random_uuid(id))
}

/// A row with the encoding of its key.
struct Entry {
    partition: Vec<u8>,
    clustering: Vec<u8>,
    values: Vec<Native>,
}
impl Entry {
    /// `values` can be the first ones of a row.
    fn new(table: &Table, values: Vec<Native>) -> Self {
        let (mut partition, mut clustering) = (Vec::new(), Vec::new());
        for (place, (value, column)) in values.iter().zip(&table.columns).enumerate() {
            let part = || column.place(&value.encode(&column.of).unwrap_or_default());
            if place < table.partition {
                partition.extend(part());
            } else if place < table.keys {
                clustering.extend(part());
            }
        }
        Self {
            partition,
            clustering,
            values,
        }
    }
    fn record(&self, table: &Table) -> (Record, usize) {
        let (mut record, mut size) = (Record::default(), 0);
        for (column, value) in table.columns.iter().zip(&self.values) {
            let value = value.encode(&column.of);
            size += value.as_ref().map_or(0, Vec::len);
            if column.key.is_some() {
                record.keys.push(value.unwrap_or_default());
            } else if let Some(value) = value {
                let cell = Cell { expires: 0, value };
                record.cells.insert(column.index as u64, cell);
            }
        }
        (record, size)
    }
}

/// Whether rows that start with this key can be in the span and after the
/// cursor. The start of a key decides unless it is that of the other key too.
fn possible(start: &Entry, way: &Way<'_>) -> bool {
    let against = |other: &[u8]| {
        let size = other.len().min(start.clustering.len());
        start.clustering.as_slice().cmp(&other[..size])
    };
    let outside = way.span.partition.as_ref().is_some_and(|partition| {
        start.partition != *partition
            || against(&way.span.low).is_lt()
            || way
                .span
                .high
                .as_ref()
                .is_some_and(|high| against(high).is_gt())
    });
    let passed = way.from.is_some_and(|from| {
        let order = start.partition.cmp(&from.partition);
        directed(way, order.then_with(|| against(&from.clustering))).is_lt()
    });
    !outside && !passed
}
fn wanted(entry: &Entry, way: &Way<'_>) -> bool {
    let outside = way.span.partition.is_some()
        && (entry.clustering < way.span.low
            || way
                .span
                .high
                .as_ref()
                .is_some_and(|high| entry.clustering >= *high));
    let passed = way.from.is_some_and(|from| {
        let order = entry.partition.cmp(&from.partition);
        let order = order.then_with(|| entry.clustering.cmp(&from.clustering));
        directed(way, order).is_le()
    });
    !outside && !passed
}
fn directed(way: &Way<'_>, order: Ordering) -> Ordering {
    if way.back { order.reverse() } else { order }
}

impl<B: Backend> Work<'_, B> {
    /// The keys of the resources of a kind in the Region, in their order: a
    /// keyspace, or a table or a type in it.
    pub fn names(&self, kind: Kind) -> Result<Vec<Vec<String>>, Refusal> {
        let of = |name: &str| name.split('.').map(str::to_owned).collect::<Vec<_>>();
        let (stored, mut names) = match kind {
            Kind::Node => return Ok(vec![of("local")]),
            Kind::Keyspace => (
                "keyspace",
                SYSTEM[..3].iter().map(|name| of(name)).collect(),
            ),
            Kind::Table => (
                "table",
                system::TABLES.keys().map(|name| of(name)).collect(),
            ),
            Kind::Type => ("type", Vec::new()),
        };
        self.look(|tx| {
            let mut statement = tx.prepare("SELECT parent, name FROM aws_catalog_resources WHERE service=? AND region=? AND kind=?")?;
            let mut rows = statement.query([SERVICE, &self.place.region, stored])?;
            while let Some(row) = rows.next()? {
                let mut name = vec![row.get(0)?, row.get(1)?];
                if kind == Kind::Keyspace {
                    name.remove(0); // it has no parent
                }
                names.push(name);
            }
            Ok(())
        })?;
        names.sort();
        Ok(names)
    }

    /// Visit the rows of a system table until the visitor wants no more. Only
    /// the resources that can have such rows are read, and the rows of each are
    /// gone before the next one is. A look at the store waits for every other
    /// busy client, and drivers wait two seconds for a table of the schema. So
    /// one look reads many resources, and ends before all clients have to wait.
    pub fn scan_system(
        &self,
        table: &Table,
        system: &System,
        way: &Way<'_>,
        visit: &mut Visit<'_>,
    ) -> Result<(), Refusal> {
        let Some(kind) = system.kind else {
            return Ok(());
        };
        let mut names = self.names(kind)?;
        names.retain(|name| {
            let start = Entry::new(table, name.iter().map(|word| said(word)).collect());
            possible(&start, way)
        });
        if !way.back {
            names.reverse(); // the next one is the last
        }
        let mut next = |tx: Option<&Transaction<'_>>, name: Vec<String>| {
            let mut entries = self
                .rows(system.view, tx, &name)?
                .into_iter()
                .map(|values| Entry::new(table, values))
                .collect::<Vec<_>>();
            entries.sort_by(|a, b| directed(way, a.clustering.cmp(&b.clustering)));
            for entry in entries.iter().filter(|entry| wanted(entry, way)) {
                let (record, size) = entry.record(table);
                if !visit(&entry.partition, &entry.clustering, size, &record)? {
                    return Ok(false);
                }
            }
            Ok::<_, Refusal>(true)
        };
        while let Some(name) = names.pop() {
            // The name of a keyspace or of a system table is enough.
            let more = if kind == Kind::Keyspace || system::TABLES.contains_key(&name.join(".")) {
                next(None, name)?
            } else {
                self.look(|tx| {
                    let began = self.backend.elapsed();
                    let mut more = next(Some(tx), name)?;
                    while more && self.backend.elapsed().saturating_sub(began) < QUICK / 2 {
                        let Some(name) = names.pop() else {
                            break;
                        };
                        self.late()?;
                        more = next(Some(tx), name)?;
                    }
                    Ok(more)
                })?
            };
            if !more {
                break;
            }
        }
        Ok(())
    }

    /// The rows of one resource. One that was deleted meanwhile has none.
    fn rows(
        &self,
        view: View,
        tx: Option<&Transaction<'_>>,
        name: &[String],
    ) -> Result<Vec<Vec<Native>>, Refusal> {
        let (Some(keyspace), Some(name)) = (name.first(), name.last()) else {
            return Ok(Vec::new());
        };
        match view {
            View::Keyspaces => return Ok(vec![keyspace_row(name)]),
            View::Local => {
                return tx
                    .map(|tx| self.local(tx))
                    .transpose()
                    .map(|row| row.into_iter().collect());
            }
            View::Types => {
                let row = tx
                    .map(|tx| self.find(tx, "type", keyspace, name))
                    .transpose()?;
                return Ok(row.flatten().iter().map(type_row).collect());
            }
            View::Tables | View::TablesWithState | View::Columns => {}
        }
        let Some((table, shown)) = self.shown(tx, keyspace, name)? else {
            return Ok(Vec::new());
        };
        Ok(match view {
            View::Columns => column_rows(&table),
            _ => vec![table_row(
                &table,
                &shown,
                matches!(view, View::TablesWithState),
            )],
        })
    }

    fn find(
        &self,
        db: &Connection,
        kind: &str,
        keyspace: &str,
        name: &str,
    ) -> Result<Option<tenka_sim_aws_catalog::store::Row>, Refusal> {
        let region = &self.place.region;
        match read::find_by(db, SERVICE, region, kind, keyspace, name, "name") {
            Ok(row) => Ok(Some(row)),
            Err(Error::Database(rusqlite::Error::QueryReturnedNoRows)) => Ok(None),
            Err(error) => Err(error.into()),
        }
    }

    /// The schema of a table. One that statements cannot use is like a table
    /// that does not exist. A statement on it says why.
    fn shown(
        &self,
        tx: Option<&Transaction<'_>>,
        keyspace: &str,
        name: &str,
    ) -> Result<Option<(Arc<Table>, Shown)>, Refusal> {
        if let Some(table) = system::TABLES.get(&format!("{keyspace}.{name}")) {
            return Ok(Some((table.clone(), Shown::default())));
        }
        let Some(tx) = tx else {
            return Ok(None);
        };
        let Some(row) = self.find(tx, "table", keyspace, name)? else {
            return Ok(None);
        };
        let shown = Shown {
            comment: object(&row.document, "comment")
                .map_or("", |comment| text(comment, "message"))
                .to_owned(),
            created: created(row.document.get("creationTimestamp")),
        };
        match self.typed(tx, keyspace, |types, source| Table::of(row, types, source)) {
            Ok(table) => Ok(Some((Arc::new(table), shown))),
            Err(refusal) if refusal.cause == Cause::Schema => Ok(None),
            Err(refusal) => Err(refusal),
        }
    }

    fn local(&self, tx: &Transaction<'_>) -> Result<Vec<Native>, Refusal> {
        let region = self.place.region.as_str();
        let (count, generations, last): (i64, i64, i64) = tx.query_row(
            "SELECT COUNT(*), COALESCE(SUM(generation),0), COALESCE(MAX(seq),0) FROM aws_catalog_resources WHERE service=? AND region=?",
            [SERVICE, region],
            |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)),
        )?;
        let address = Native::Bytes(vec![127, 0, 0, 1]);
        let schema = [count, generations, last].map(|number| number.to_string());
        Ok(vec![
            said("local"),
            said("COMPLETED"),
            address.clone(),
            said("Amazon Keyspaces"),
            said(VERSION),
            said(region),
            Native::Whole(1),
            stable(&["host", region, &self.place.account]),
            address.clone(),
            said("4"),
            said("org.apache.cassandra.dht.Murmur3Partitioner"),
            said(&format!("{region}-1")),
            said(RELEASE),
            address,
            stable(&["schema", &schema[0], &schema[1], &schema[2]]),
            Native::Null,
            Native::Texts(vec!["0".into()]),
            Native::Null,
        ])
    }
}

/// What a system table shows of a table beside its schema.
#[derive(Default)]
struct Shown {
    comment: String,
    /// Milliseconds since 1970 began.
    created: Option<i64>,
}

fn created(value: Option<&Raw>) -> Option<i64> {
    match value? {
        Raw::String(text) => clock::timestamp(text),
        Raw::Number(text) => {
            let seconds = text.parse::<f64>().ok()?;
            Some(seconds.trunc() as i64 * 1000 + (seconds.fract() * 1e3).round() as i64)
        }
        _ => None,
    }
}

fn keyspace_row(name: &str) -> Vec<Native> {
    let class = if SYSTEM.contains(&name) {
        "org.apache.cassandra.locator.LocalStrategy"
    } else {
        "SingleRegionStrategy"
    };
    vec![said(name), Native::Flag(true), pair("class", class)]
}

fn table_row(table: &Table, shown: &Shown, state: bool) -> Vec<Native> {
    let class = |name: &str| pair("class", &format!("com.amazonaws.cassandra.{name}"));
    let (keyspace, name) = (&table.keyspace, &table.name);
    let mut row = vec![
        said(keyspace),
        said(name),
        Native::Real(0.01),
        class("DefaultCaching"),
        said(&shown.comment),
        class("DefaultCompaction"),
        class("DefaultCompression"),
        Native::Real(1.0),
        Native::Real(0.0),
        Native::Whole(table.seconds),
        Native::Texts(Vec::new()),
        Native::Texts(vec!["compound".into()]),
        Native::Whole(7_776_000),
        stable(&["table", keyspace, name, &table.seq().to_string()]),
        Native::Whole(2048),
        Native::Whole(3_600_000),
        Native::Whole(128),
        Native::Real(0.0),
        said("99PERCENTILE"),
    ];
    if state {
        row.push(shown.created.map_or(Native::Null, Native::Whole));
        row.push(said("ACTIVE"));
    }
    row
}

fn column_rows(table: &Table) -> Vec<Vec<Native>> {
    let rows = table.columns.iter().map(|column| {
        let (mut order, mut position) = ("none", column.key.map_or(-1, |key| key as i64));
        if column.role == Role::Clustering {
            position -= table.partition as i64;
            order = if column.descending { "desc" } else { "asc" };
        }
        vec![
            said(&table.keyspace),
            said(&table.name),
            said(&column.name),
            said(order),
            Native::Bytes(column.name.as_bytes().to_vec()),
            said(column.role.name()),
            Native::Whole(position),
            said(&column.of.to_string()),
        ]
    });
    rows.collect()
}

fn type_row(row: &tenka_sim_aws_catalog::store::Row) -> Vec<Native> {
    let fields = |member| {
        objects(row.document.get("fieldDefinitions"))
            .map(|field| text(field, member).to_owned())
            .collect()
    };
    vec![
        said(&row.parent),
        said(&row.name),
        Native::Texts(fields("name")),
        Native::Texts(fields("type")),
    ]
}
