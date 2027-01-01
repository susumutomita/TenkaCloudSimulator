//! DocumentDB advertises the bound loopback port only while at least one
//! tracked instance and its cluster are available. Target selection runs
//! earlier so binding can happen during creation and restart.
use super::clusters;
use crate::{
    ports::Directory,
    raw::Raw,
    references,
    store::{self, Row, read},
};
use rusqlite::Connection;
use time::OffsetDateTime;

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Release {
    pub version: String,
    pub wire: i32,
    pub retries: bool,
}

fn release(version: &str) -> Option<Release> {
    let version = match version {
        "" | "8.0" => "8.0.2",
        v => v,
    };
    let mut parts = version.split('.');
    let major = parts.next()?;
    let minor = parts.next()?;
    let patch = parts.next().unwrap_or("0");
    if parts.next().is_some() || !patch.bytes().all(|c| c.is_ascii_digit()) {
        return None;
    }
    let n = patch.parse::<u16>().ok()?;
    let wire = match (major, minor) {
        ("3", "6") => 6,
        ("4", "0") => 7,
        ("5", "0") => 13,
        ("8", "0") => 25,
        _ => return None,
    };
    Some(Release {
        version: format!("{major}.{minor}.{patch}"),
        wire,
        retries: major == "8" && n >= 2,
    })
}

pub fn port_id(cluster: &Row) -> String {
    format!("{}#{}", cluster.arn, cluster.seq)
}

fn clock(now: i64) -> store::Result<OffsetDateTime> {
    OffsetDateTime::from_unix_timestamp_nanos(i128::from(now) * 1_000_000)
        .map_err(|_| store::Error::Invalid("invalid DocumentDB clock"))
}

fn storage(e: references::Error) -> store::Error {
    match e {
        references::Error::Store(e) => e,
        references::Error::Modeled(e) => store::Error::Fault(e.fault),
    }
}

pub fn targets(conn: &Connection, now: i64) -> store::Result<Vec<(Row, Release)>> {
    let now = clock(now)?;
    let mut targets = Vec::new();
    for cluster in read::list_kind(conn, "rds", "dbCluster")? {
        let doc = &cluster.document;
        if clusters::docdb(doc) != "docdb" || !clusters::tracked(doc) {
            continue;
        }
        let Some(release) = release(match doc.get("EngineVersion") {
            Some(Raw::String(s)) => s,
            _ => "",
        }) else {
            continue;
        };
        let Ok(status) = clusters::status(doc, now) else {
            continue;
        };
        if matches!(status.as_str(), "stopping" | "stopped") {
            continue;
        }
        if !clusters::members(conn, &cluster, false)
            .map_err(storage)?
            .is_empty()
        {
            targets.push((cluster, release));
        }
    }
    Ok(targets)
}

/// The caller reads and verifies the current cluster in the same transaction.
pub fn serving(conn: &Connection, cluster: &Row, now: i64) -> store::Result<bool> {
    let members = clusters::members(conn, cluster, false).map_err(storage)?;
    ready(cluster, &members, clock(now)?).map_err(storage)
}

fn ready(cluster: &Row, members: &[Row], now: OffsetDateTime) -> references::Result<bool> {
    if clusters::status(&cluster.document, now)? != "available" {
        return Ok(false);
    }
    for member in members {
        if clusters::tracked(&member.document)
            && clusters::status(&member.document, now)? == "available"
        {
            return Ok(true);
        }
    }
    Ok(false)
}

pub(super) fn endpoint(
    directory: Option<&Directory>,
    cluster: &Row,
    members: &[Row],
    now: OffsetDateTime,
) -> references::Result<Option<u16>> {
    let Some(directory) = directory else {
        return Ok(None);
    };
    let id = port_id(cluster);
    let port = directory
        .endpoints
        .read()
        .ok()
        .and_then(|entries| entries.iter().find(|e| e.id == id).map(|e| e.number));
    if port.is_some()
        && clusters::docdb(&cluster.document) == "docdb"
        && ready(cluster, members, now)?
    {
        Ok(port)
    } else {
        Ok(None)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::store::{testing::db, write};
    use time::Duration;

    #[test]
    fn advertised_release_preserves_patch_digits() {
        for (v, expected, wire, retries) in [
            ("", "8.0.2", 25, true),
            ("8.0", "8.0.2", 25, true),
            ("8.0.1", "8.0.1", 25, false),
            ("8.0.002", "8.0.002", 25, true),
            ("3.6", "3.6.0", 6, false),
            ("4.0.9", "4.0.9", 7, false),
            ("5.0.65535", "5.0.65535", 13, false),
        ] {
            assert_eq!(
                release(v),
                Some(Release {
                    version: expected.into(),
                    wire,
                    retries
                })
            );
        }
        for bad in [
            "8",
            "8.0.",
            "8.0.+2",
            "8.0.65536",
            "5.0.1.1",
            "6.0",
            "5.1",
            "03.6",
        ] {
            assert_eq!(release(bad), None);
        }
    }

    fn record(seq: i64, name: &str) -> Row {
        let mut r = Row {
            service: "rds".into(),
            kind: if seq == 1 { "dbCluster" } else { "dbInstance" }.into(),
            region: "us-east-1".into(),
            name: name.into(),
            id: name.into(),
            arn: format!("arn:{name}"),
            seq,
            generation: 1,
            ..Default::default()
        };
        r.document
            .insert("Engine".into(), Raw::String("docdb".into()));
        if seq != 1 {
            r.document
                .insert("DBClusterIdentifier".into(), Raw::String("cluster".into()));
        }
        clusters::mark(&mut r.document, "creating", OffsetDateTime::UNIX_EPOCH);
        r
    }

    #[test]
    fn bound_before_ready_and_during_automatic_restart() {
        let conn = db();
        let tx = conn.unchecked_transaction().unwrap();
        let mut c = record(1, "cluster");
        clusters::mark(&mut c.document, "stopping", OffsetDateTime::UNIX_EPOCH);
        write::insert_row(&tx, &c).unwrap();
        let start = Duration::days(7).whole_seconds() * 1000 + 3000;
        assert!(targets(&tx, start).unwrap().is_empty());
        write::insert_row(&tx, &record(2, "primary")).unwrap();
        for time in [0, 3000, start - 1] {
            assert!(targets(&tx, time).unwrap().is_empty());
            assert!(!serving(&tx, &c, time).unwrap());
        }
        assert_eq!(
            targets(&tx, start).unwrap(),
            vec![(c.clone(), release("").unwrap())]
        );
        assert!(!serving(&tx, &c, start + 2999).unwrap());
        assert!(serving(&tx, &c, start + 3000).unwrap());
    }

    #[test]
    fn writer_and_cluster_use_live_port_only_for_current_generation() {
        use crate::{dispatch::Fields, ports::Open, rds::view::DatabaseView};
        let conn = db();
        let tx = conn.unchecked_transaction().unwrap();
        let c = record(1, "cluster");
        let primary = record(2, "writer");
        let replica = record(3, "replica");
        for row in [&c, &primary, &replica] {
            write::insert_row(&tx, row).unwrap();
        }
        assert_eq!(targets(&tx, 0).unwrap().len(), 1);
        assert!(!serving(&tx, &c, 2999).unwrap());
        let directory = Directory {
            authority: Default::default(),
            endpoints: Default::default(),
        };
        let port = Open {
            id: "arn:cluster#9".into(),
            number: 19001,
            action: "rds:ModifyDBCluster".into(),
            region: c.region.clone(),
            service: "Amazon DocumentDB".into(),
            resource: c.arn.clone(),
            protocol: "mongodb".into(),
            secure: true,
        };
        directory.endpoints.write().unwrap().push(port);
        let view = DatabaseView {
            db: &tx,
            now: clock(3000).unwrap(),
        };
        let show = |row: &Row, list| {
            let mut out = Fields::new();
            view.decorate_row(row, &mut out, false, list, Some(&directory))
                .unwrap();
            out
        };
        assert!(!show(&c, true).contains_key("Endpoint"));
        directory.endpoints.write().unwrap()[0].id = port_id(&c);
        assert!(!show(&c, false).contains_key("Endpoint"));
        let out = show(&c, true);
        assert_eq!(out["Port"], Raw::Number("19001".into()));
        assert_eq!(out["Endpoint"], Raw::String("127.0.0.1".into()));
        assert!(!out.contains_key("ReaderEndpoint"));
        assert_eq!(
            show(&primary, true)["Endpoint"],
            Raw::Object(Fields::from([
                ("Address".into(), out["Endpoint"].clone()),
                ("Port".into(), out["Port"].clone())
            ]))
        );
        assert!(!show(&replica, true).contains_key("Endpoint"));
    }

    #[test]
    fn skips_legacy_members_and_checks_readable_transitions_in_order() {
        let cluster = record(1, "cluster");
        let mut old = record(2, "legacy");
        old.document.remove("SimulatorDocDBState");
        let live = record(3, "live");
        let mut damaged = record(4, "damaged");
        damaged.document.remove("SimulatorDocDBSince");
        let now = clock(3000).unwrap();
        assert!(!ready(&cluster, std::slice::from_ref(&old), now).unwrap());
        assert!(ready(&cluster, &[old, live.clone(), damaged.clone()], now).unwrap());
        assert!(ready(&cluster, &[damaged, live], now).is_err());
    }
}
