//! MemoryDB stores typed JSON documents. Validate every recognized field,
//! including fields outside the access decision, as Go's decodeDoc does.
use super::{Raw, Row, store};

const CLUSTER: &str = "stored Amazon MemoryDB cluster is invalid";
const ACL: &str = "stored Amazon MemoryDB ACL is invalid";

#[derive(Default)]
pub(super) struct Cluster<'a> {
    pub acl: &'a str,
    pub version: &'a str,
}

// JSON decoding into the Go structs matches ASCII field names by simple fold.
fn field(name: &str) -> String {
    name.chars()
        .map(|c| match c {
            'K' => 'k',
            'ſ' => 's',
            _ => c.to_ascii_lowercase(),
        })
        .collect()
}

fn integer(value: &Raw) -> Option<i64> {
    if let Raw::Number(s) = value {
        s.parse().ok()
    } else {
        None
    }
}

fn strings(value: &Raw) -> Option<&[Raw]> {
    match value {
        Raw::Array(items)
            if items
                .iter()
                .all(|v| matches!(v, Raw::String(_) | Raw::Null)) =>
        {
            Some(items)
        }
        _ => None,
    }
}

pub(super) fn cluster(row: &Row) -> store::Result<Cluster<'_>> {
    let mut cluster = Cluster::default();
    let mut phase = "";
    let mut shards = 0;
    for (key, value) in &row.document {
        let bad = store::Error::Invalid(CLUSTER);
        match (field(key).as_str(), value) {
            (_, Raw::Null) => {}
            ("phase", Raw::String(s)) => phase = s,
            ("aclname", Raw::String(s)) => cluster.acl = s,
            ("engineversion", Raw::String(s)) => cluster.version = s,
            ("phase" | "aclname" | "engineversion", _) => return Err(bad),
            ("numshards", _) => shards = integer(value).ok_or(bad)?,
            ("since" | "numreplicaspershard" | "snapshotretentionlimit", _) => {
                integer(value).ok_or(bad)?;
            }
            ("securitygroupids", _) => {
                strings(value).ok_or(bad)?;
            }
            ("tlsenabled" | "autominorversionupgrade", v) if !matches!(v, Raw::Bool(_)) => {
                return Err(bad);
            }
            (
                "description" | "nodetype" | "engine" | "parametergroupname" | "subnetgroupname"
                | "maintenancewindow" | "networktype" | "ipdiscovery",
                v,
            ) if !matches!(v, Raw::String(_)) => return Err(bad),
            _ => {}
        }
    }
    if phase.is_empty() || shards < 1 || cluster.acl.is_empty() {
        return Err(store::Error::Invalid(CLUSTER));
    }
    Ok(cluster)
}

pub(super) fn member(acl: &Row, name: &str) -> store::Result<bool> {
    let mut phase = "";
    let mut names = None;
    for (key, value) in &acl.document {
        let bad = store::Error::Invalid(ACL);
        match (field(key).as_str(), value) {
            ("usernames", Raw::Null) => names = None,
            ("usernames", _) => names = Some(strings(value).ok_or(bad)?),
            (_, Raw::Null) => {}
            ("phase", Raw::String(s)) => phase = s,
            ("phase", _) => return Err(bad),
            ("since", _) => {
                integer(value).ok_or(bad)?;
            }
            _ => {}
        }
    }
    if phase.is_empty() {
        return Err(store::Error::Invalid(ACL));
    }
    Ok(names
        .ok_or(store::Error::Invalid(ACL))?
        .iter()
        .any(|v| match v {
            Raw::String(s) => s == name,
            Raw::Null => name.is_empty(),
            _ => false,
        }))
}
