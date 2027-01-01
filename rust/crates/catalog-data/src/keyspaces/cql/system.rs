//! The system keyspaces, from which drivers learn the cluster and the schema.
//! Their tables are computed from the catalog at every read and never stored.
use super::{
    table::{Column, Role, Table},
    types::{Nowhere, Types},
    view::{Kind, System, View},
};
use std::{
    collections::BTreeMap,
    sync::{Arc, LazyLock},
};

macro_rules! options {
    () => {
        "; bloom_filter_fp_chance double; caching frozen<map<text, text>>; comment text; compaction frozen<map<text, text>>; compression frozen<map<text, text>>; crc_check_chance double; dclocal_read_repair_chance double; default_time_to_live int; extensions frozen<map<text, blob>>; flags frozen<set<text>>; gc_grace_seconds int; id uuid; max_index_interval int; memtable_flush_period_in_ms int; min_index_interval int; read_repair_chance double; speculative_retry text"
    };
}
const KEYSPACES: &str =
    "keyspace_name text; durable_writes boolean; replication frozen<map<text, text>>";
const TABLES_OF_SCHEMA: &str = concat!("keyspace_name text; table_name text", options!());
const TABLES_WITH_STATE: &str = concat!(
    "keyspace_name text; table_name text",
    options!(),
    "; creation_time timestamp; status text"
);
const COLUMNS: &str = "keyspace_name text; table_name text; column_name text; clustering_order text; column_name_bytes blob; kind text; position int; type text";
const TYPES: &str = "keyspace_name text; type_name text; field_names frozen<list<text>>; field_types frozen<list<text>>";

/// Name, columns of the partition key and of the whole key, columns, and where
/// the rows come from.
type Definition = (&'static str, [usize; 2], &'static str, Option<System>);

const fn rows(kind: Kind, view: View) -> Option<System> {
    Some(System {
        kind: Some(kind),
        view,
    })
}

const DEFINITIONS: &[Definition] = &[
    (
        "system.local",
        [1, 1],
        "key text; bootstrapped text; broadcast_address inet; cluster_name text; cql_version text; data_center text; gossip_generation int; host_id uuid; listen_address inet; native_protocol_version text; partitioner text; rack text; release_version text; rpc_address inet; schema_version uuid; thrift_version text; tokens set<text>; truncated_at map<uuid, blob>",
        rows(Kind::Node, View::Local),
    ),
    // The simulator is one node, which clients reach at one address.
    (
        "system.peers",
        [1, 1],
        "peer inet; data_center text; host_id uuid; preferred_ip inet; rack text; release_version text; rpc_address inet; schema_version uuid; tokens set<text>",
        None,
    ),
    (
        "system.peers_v2",
        [1, 2],
        "peer inet; peer_port int; data_center text; host_id uuid; native_address inet; native_port int; preferred_ip inet; preferred_port int; rack text; release_version text; schema_version uuid; tokens set<text>",
        None,
    ),
    (
        "system_schema.keyspaces",
        [1, 1],
        KEYSPACES,
        rows(Kind::Keyspace, View::Keyspaces),
    ),
    (
        "system_schema.tables",
        [1, 2],
        TABLES_OF_SCHEMA,
        rows(Kind::Table, View::Tables),
    ),
    (
        "system_schema.columns",
        [1, 3],
        COLUMNS,
        rows(Kind::Table, View::Columns),
    ),
    (
        "system_schema.types",
        [1, 2],
        TYPES,
        rows(Kind::Type, View::Types),
    ),
    (
        "system_schema.functions",
        [1, 3],
        "keyspace_name text; function_name text; argument_types frozen<list<text>>; argument_names frozen<list<text>>; body text; called_on_null_input boolean; language text; return_type text",
        None,
    ),
    (
        "system_schema.aggregates",
        [1, 3],
        "keyspace_name text; aggregate_name text; argument_types frozen<list<text>>; final_func text; initcond text; return_type text; state_func text; state_type text",
        None,
    ),
    (
        "system_schema.triggers",
        [1, 3],
        "keyspace_name text; table_name text; trigger_name text; options frozen<map<text, text>>",
        None,
    ),
    (
        "system_schema.indexes",
        [1, 3],
        "keyspace_name text; table_name text; index_name text; kind text; options frozen<map<text, text>>",
        None,
    ),
    (
        "system_schema.views",
        [1, 2],
        "keyspace_name text; view_name text; base_table_id uuid; base_table_name text; include_all_columns boolean; where_clause text",
        None,
    ),
    (
        "system_schema_mcs.keyspaces",
        [1, 1],
        KEYSPACES,
        rows(Kind::Keyspace, View::Keyspaces),
    ),
    (
        "system_schema_mcs.tables",
        [1, 2],
        TABLES_WITH_STATE,
        rows(Kind::Table, View::TablesWithState),
    ),
    (
        "system_schema_mcs.columns",
        [1, 3],
        COLUMNS,
        rows(Kind::Table, View::Columns),
    ),
    (
        "system_schema_mcs.types",
        [1, 2],
        TYPES,
        rows(Kind::Type, View::Types),
    ),
];

/// The tables by keyspace and name.
pub static TABLES: LazyLock<BTreeMap<String, Arc<Table>>> = LazyLock::new(|| {
    DEFINITIONS
        .iter()
        .filter_map(|(name, keys, columns, system)| {
            let (keyspace, table) = name.split_once('.')?;
            let columns = columns
                .split("; ")
                .enumerate()
                .map(|(index, column)| column_of(index, column, *keys))
                .collect::<Option<Vec<_>>>()?;
            let system = system.unwrap_or(System {
                kind: None,
                view: View::Local,
            });
            let table = Table::system(keyspace, table, columns, *keys, system);
            Some(((*name).to_owned(), Arc::new(table)))
        })
        .collect()
});

fn column_of(index: usize, column: &str, [partition, keys]: [usize; 2]) -> Option<Column> {
    let (name, of) = column.split_once(' ')?;
    Some(Column {
        name: name.into(),
        of: Types::default().parse(of, &mut Nowhere).ok()?,
        role: if index < partition {
            Role::Partition
        } else if index < keys {
            Role::Clustering
        } else {
            Role::Regular
        },
        descending: false,
        key: (index < keys).then_some(index),
        index,
    })
}
