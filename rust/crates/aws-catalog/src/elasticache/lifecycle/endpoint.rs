use super::text;
use crate::{
    dispatch::Fields,
    raw::Raw,
    store::{self, Row, read},
};
use rusqlite::Connection;

pub fn port_id(row: &Row) -> String {
    format!("{}#{}", row.arn, row.seq)
}

pub fn version(version: &str) -> String {
    let mut result = if version.is_empty() {
        "7.1".into()
    } else {
        version.replace('x', "2")
    };
    for _ in result.matches('.').count()..2 {
        result.push_str(".0");
    }
    result
}

/// A target is selected from stored configuration independent of its
/// projected status. The native port owner handles loopback binding.
#[derive(Debug, Clone, PartialEq)]
pub struct Endpoint {
    pub row: Row,
    pub engine: String,
    pub version: String,
    pub cluster: bool,
    pub secure: bool,
}

pub fn targets(db: &Connection) -> store::Result<Vec<Endpoint>> {
    let mut targets = Vec::new();
    for kind in ["cacheCluster", "replicationGroup"] {
        for row in read::list_kind(db, "elasticache", kind)? {
            let engine = match text(&row.document, "Engine") {
                "" if kind == "replicationGroup" => "redis",
                name @ ("redis" | "valkey") => name,
                _ => continue,
            };
            targets.push(Endpoint {
                engine: engine.into(),
                version: version(text(&row.document, "EngineVersion")),
                cluster: text(&row.document, "ClusterMode") == "enabled",
                secure: row.document.get("TransitEncryptionEnabled") == Some(&Raw::Bool(true)),
                row,
            });
        }
    }
    Ok(targets)
}

fn string(s: &str) -> Raw {
    Raw::String(s.into())
}

pub(super) fn project(
    kind: &str,
    row: &Row,
    document: &mut Fields,
    show_nodes: bool,
    endpoint: &dyn Fn(&str) -> Option<u16>,
) {
    let Some(port) = endpoint(&port_id(row)) else {
        return;
    };
    let address = Raw::Object(Fields::from([
        ("Address".into(), string("127.0.0.1")),
        ("Port".into(), Raw::Number(port.to_string())),
    ]));
    match kind {
        "cacheCluster" if show_nodes => {
            let created = document
                .get("CacheClusterCreateTime")
                .cloned()
                .unwrap_or(Raw::Null);
            let node = Fields::from([
                ("CacheNodeId".into(), string("0001")),
                ("CacheNodeStatus".into(), string("available")),
                ("CacheNodeCreateTime".into(), created),
                ("Endpoint".into(), address),
            ]);
            document.insert("CacheNodes".into(), Raw::Array(vec![Raw::Object(node)]));
        }
        "replicationGroup" => {
            let mut group = Fields::from([
                ("NodeGroupId".into(), string("0001")),
                ("Status".into(), string("available")),
            ]);
            if text(&row.document, "ClusterMode") == "enabled" {
                document.insert("ConfigurationEndpoint".into(), address);
                group.insert("Slots".into(), string("0-16383"));
            } else {
                group.insert("PrimaryEndpoint".into(), address);
            }
            document.insert("NodeGroups".into(), Raw::Array(vec![Raw::Object(group)]));
        }
        _ => {}
    }
}
