//! The schema of a table, as statements need it.
use super::{
    statement::Operator,
    types::{MAX_NODES, Scalar, Shape, Source, Type, Types},
    view::System,
    wire::{Refusal, short},
};
use crate::keyspaces::{
    checks::{object, objects},
    names::lower,
};
use std::{cmp::Ordering, collections::BTreeMap, sync::Arc};
use tenka_sim_aws_catalog::{attach::text, handover::quote, raw::Raw, store::Row};

pub const MAX_ROW: usize = 1 << 20;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Role {
    Partition,
    Clustering,
    Static,
    Regular,
}
impl Role {
    pub fn name(self) -> &'static str {
        match self {
            Self::Partition => "partition_key",
            Self::Clustering => "clustering",
            Self::Static => "static",
            Self::Regular => "regular",
        }
    }
}

#[derive(Debug)]
pub struct Column {
    pub name: String,
    pub of: Arc<Type>,
    pub role: Role,
    pub descending: bool,
    /// The position in the primary key.
    pub key: Option<usize>,
    /// The position in the stored schema, which only grows at its end.
    pub index: usize,
}
impl Column {
    /// The encoding of a value in a key. Its bytes compare in the order of the
    /// column.
    pub fn place(&self, value: &[u8]) -> Vec<u8> {
        let mut part = vec![1];
        self.of.order(&mut part, value);
        if self.descending {
            for byte in &mut part[1..] {
                *byte = !*byte;
            }
        }
        part
    }
    /// Whether an operator limits the keys from above. A descending column has
    /// the larger values first.
    pub fn upper(&self, operator: Operator) -> bool {
        operator.below() != self.descending
    }
}

#[derive(Debug)]
pub struct Table {
    pub keyspace: String,
    pub name: String,
    /// The stored table without its document. None for a system table.
    pub owner: Option<Row>,
    /// The default Time to Live in seconds.
    pub seconds: i64,
    /// Whether rows may have a Time to Live of their own.
    pub ttl: bool,
    /// Whether clients give the times of their writes.
    pub stamped: bool,
    /// As `SELECT *` returns them, the primary key first.
    pub columns: Vec<Column>,
    places: BTreeMap<String, usize>,
    /// Columns of the primary key.
    pub keys: usize,
    /// Columns of the partition key.
    pub partition: usize,
    pub system: Option<System>,
}

/// What the schema says about a column beside its type.
#[derive(Clone, Copy)]
struct Placed {
    role: Role,
    descending: bool,
    key: Option<usize>,
}

impl Table {
    pub fn system(
        keyspace: &str,
        name: &str,
        columns: Vec<Column>,
        [partition, keys]: [usize; 2],
        system: System,
    ) -> Self {
        let mut table = Self {
            keyspace: keyspace.into(),
            name: name.into(),
            owner: None,
            seconds: 0,
            ttl: false,
            stamped: false,
            columns,
            places: BTreeMap::new(),
            keys,
            partition,
            system: Some(system),
        };
        table.index();
        table
    }

    /// Read the schema of a stored table.
    pub fn of(mut row: Row, types: &mut Types, source: &mut dyn Source) -> Result<Self, Refusal> {
        // The document has many times the size of what a statement needs of it.
        let document = std::mem::take(&mut row.document);
        row.tags.clear();
        let none = BTreeMap::new();
        let schema = object(&document, "schemaDefinition").unwrap_or(&none);
        let enabled = |member, sign| {
            object(&document, member).is_some_and(|fields| text(fields, "status") == sign)
        };
        let seconds = match document.get("defaultTimeToLive") {
            Some(Raw::Number(seconds)) => seconds.parse().unwrap_or(0),
            _ => 0,
        };
        let mut placed = BTreeMap::new();
        let mut place = |member, role| {
            for entry in objects(schema.get(member)) {
                let key = (role != Role::Static).then_some(placed.len());
                let descending = text(entry, "orderBy") == "DESC";
                placed.insert(
                    lower(text(entry, "name")),
                    Placed {
                        role,
                        descending,
                        key,
                    },
                );
            }
            placed.len()
        };
        let partition = place("partitionKeys", Role::Partition);
        let keys = place("clusteringKeys", Role::Clustering);
        place("staticColumns", Role::Static);

        let mut table = Self {
            keyspace: row.parent.clone(),
            name: row.name.clone(),
            seconds,
            ttl: seconds > 0 || enabled("ttl", "ENABLED"),
            stamped: enabled("clientSideTimestamps", "ENABLED"),
            columns: Vec::new(),
            places: BTreeMap::new(),
            keys,
            partition,
            system: None,
            owner: Some(row),
        };
        let mut nodes = 0;
        for (index, entry) in objects(schema.get("allColumns")).enumerate() {
            let name = text(entry, "name");
            let placed = placed.get(&lower(name)).copied().unwrap_or(Placed {
                role: Role::Regular,
                descending: false,
                key: None,
            });
            let of = types.parse(text(entry, "type"), source)?;
            if placed.key.is_some()
                && (of.is(Scalar::Counter) || of.is_open() && !matches!(of.shape, Shape::Tuple))
            {
                return Err(Refusal::unreadable(format!(
                    "The key column {name} of {}.{} has the type {of}, which cannot be in a key.",
                    table.keyspace, table.name
                )));
            }
            nodes += of.nodes;
            table.columns.push(Column {
                name: name.into(),
                of,
                role: placed.role,
                descending: placed.descending,
                key: placed.key,
                index,
            });
            if nodes > MAX_NODES {
                break;
            }
        }
        if nodes > MAX_NODES || partition == 0 {
            return Err(Refusal::unreadable(format!(
                "The simulator cannot read the schema of {}.{}.",
                table.keyspace, table.name
            )));
        }
        let rank = |column: &Column| {
            column.key.unwrap_or(if column.role == Role::Static {
                keys
            } else {
                keys + 1
            })
        };
        let order = |a: &Column, b: &Column| -> Ordering {
            rank(a).cmp(&rank(b)).then_with(|| a.name.cmp(&b.name))
        };
        table.columns.sort_by(order);
        table.index();
        Ok(table)
    }

    fn index(&mut self) {
        let names = self.columns.iter().map(|column| column.name.clone());
        self.places = names.zip(0..).collect();
    }

    /// The sequence number of the stored table, which no other resource ever
    /// gets.
    pub fn seq(&self) -> i64 {
        self.owner.as_ref().map_or(0, |row| row.seq)
    }

    /// The place of a column in `columns`.
    pub fn column(&self, name: &str) -> Result<usize, Refusal> {
        self.places.get(name).copied().ok_or_else(|| {
            Refusal::invalid(format!(
                "Undefined column name {} in table {}.{}",
                quote(short(name, 200)),
                self.keyspace,
                self.name
            ))
        })
    }
}
