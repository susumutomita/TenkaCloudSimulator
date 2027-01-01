use super::*;
use crate::generate::{Entropy, Generator};

fn invalid(msg: impl Into<String>) -> Error {
    Failure::from(Fault::invalid(msg)).into()
}
fn component(s: &str) -> Option<u64> {
    (!s.is_empty() && s.bytes().all(|c| c.is_ascii_digit())).then(|| s.parse().unwrap_or(u64::MAX))
}
fn version(d: &Fields) -> Result<()> {
    if d.get("HttpEndpointEnabled") != Some(&Raw::Bool(true)) {
        return Ok(());
    }
    let Some(Raw::String(v)) = d.get("EngineVersion") else {
        return Ok(());
    };
    if text(d, "Engine") == "aurora-postgresql" {
        if let Some((a, b)) = v.split_once('.')
            && let Some(min) = match component(a) {
                Some(13) => Some(11),
                Some(14) => Some(8),
                Some(15 | 18) => Some(3),
                Some(16) => Some(1),
                Some(17) => Some(4),
                _ => None,
            }
            && component(b).is_some_and(|n| n >= min)
        {
            return Ok(());
        }
        return Err(invalid(format!(
            "The RDS Data API needs Aurora PostgreSQL 13.11, 14.8, 15.3, 16.1, 17.4, 18.3 or a later minor version of those majors; EngineVersion {v} is not one."
        )));
    }
    if let Some((a, b)) = v
        .strip_prefix("8.0.mysql_aurora.3.")
        .and_then(|tail| tail.split_once('.'))
        && a.len() == 2
        && component(a).is_some_and(|n| n >= 7)
        && component(b).is_some()
    {
        return Ok(());
    }
    Err(invalid(format!(
        "The RDS Data API needs Aurora MySQL version 3.07 or later, written like 8.0.mysql_aurora.3.07.0; EngineVersion {v} is not one the simulator accepts for it."
    )))
}
pub fn aurora_create(d: &mut Fields, now: OffsetDateTime) -> Result<()> {
    let user = text(d, "MasterUsername");
    if user.len() > 16
        || !user.as_bytes().first().is_some_and(u8::is_ascii_alphabetic)
        || !user.bytes().all(|c| c.is_ascii_alphanumeric())
    {
        return Err(invalid(
            "An Aurora DB cluster needs MasterUsername: 1 to 16 letters or numbers, the first a letter.",
        ));
    }
    if let Some(Raw::String(mode)) = d.get("EngineMode")
        && mode != "provisioned"
    {
        return Err(invalid(format!(
            "The simulator creates Aurora DB clusters only with EngineMode provisioned (Aurora Serverless v2 uses it too); {mode} is not simulated."
        )));
    }
    put(d, "EngineMode", "provisioned");
    if !matches!(d.get("HttpEndpointEnabled"), Some(Raw::Bool(_))) {
        d.insert("HttpEndpointEnabled".into(), Raw::Bool(false));
    }
    version(d)?;
    put(d, AURORA_SINCE, stamp::format(now));
    Ok(())
}
pub fn creating(
    db: &Connection,
    r: &mut Row,
    op: &str,
    now: OffsetDateTime,
    entropy: &mut dyn Entropy,
) -> Result<()> {
    let d = &mut r.document;
    match r.kind.as_str() {
        "dbCluster" => {
            if !docdb(d).is_empty() {
                mark(d, "creating", now)
            }
            if aurora(d) && op != "RestoreDBClusterFromSnapshot" {
                return aurora_create(d, now);
            }
            return Ok(());
        }
        "dbInstance" => {
            let id = Generator::parse("alnum:26:db-")
                .and_then(|g| g.issue("", entropy))
                .map_err(|_| store::Error::Invalid("cannot issue DB instance identifier"))?;
            put(d, "DbiResourceId", id);
        }
        _ => return Ok(()),
    }
    let engine = docdb(d);
    let Some(Raw::String(name)) = d.get("DBClusterIdentifier") else {
        if aurora(d) {
            return Err(invalid(
                "An Aurora DB instance must name its DB cluster in DBClusterIdentifier.",
            ));
        }
        if engine.is_empty() {
            return Ok(());
        }
        return Err(invalid(format!(
            "A {engine} instance must name the cluster it belongs to in DBClusterIdentifier."
        )));
    };
    let Some(c) = cluster(db, &r.region, name)? else {
        if engine.is_empty() && !aurora(d) {
            return Ok(());
        }
        return Err(missing(name));
    };
    let cd = &c.document;
    let joined = docdb(cd);
    if !engine.is_empty() || !joined.is_empty() {
        if joined.is_empty() {
            return Err(invalid(format!(
                "The DB cluster {name} does not run the {engine} engine."
            )));
        }
        if engine != joined {
            return Err(invalid(format!(
                "The DB cluster {name} runs the {joined} engine; only a {joined} instance can join it."
            )));
        }
        if tracked(cd) {
            let s = status(cd, now)?;
            if stopped(&s) {
                return Err(conflict(format!(
                    "The cluster {name} is {s}: instances cannot be added to a stopped cluster."
                )));
            }
        }
        if members(db, &c, false)?.len() >= 16 {
            return Err(fail(
                "limit",
                "InstanceQuotaExceededFault",
                "A cluster holds at most 16 instances: one primary and 15 replicas.",
            ));
        }
        mark(d, "creating", now);
    } else if aurora(d) {
        if cd.get("Engine") != d.get("Engine") {
            return Err(invalid(format!(
                "The DB cluster {name} runs {}; an instance of engine {} cannot join it.",
                printed(cd, "Engine"),
                printed(d, "Engine")
            )));
        }
        if !aurora_tracked(cd) {
            return Err(conflict(format!(
                "The DB cluster {name} was stored by an earlier simulator release and has no lifecycle; it stays creating and takes no instances."
            )));
        }
        aurora_status(cd, now)?;
        if members(db, &c, true)?.len() >= 16 {
            return Err(fail(
                "limit",
                "InstanceQuotaExceededFault",
                "An Aurora DB cluster holds at most one writer and 15 Aurora Replicas.",
            ));
        }
        put(d, AURORA_SINCE, stamp::format(now));
    } else if aurora(cd) && aurora_tracked(cd) {
        return Err(invalid(format!(
            "The DB cluster {name} is an Aurora DB cluster; only an instance of its engine can join it."
        )));
    }
    Ok(())
}
pub fn updating(db: &Connection, r: &Row, now: OffsetDateTime) -> Result<()> {
    let d = &r.document;
    if !tracked(d) && !aurora_tracked(d) {
        return Ok(());
    }
    let Ok(old) = read::find_arn(db, "rds", &r.arn) else {
        return Ok(());
    };
    if old.seq != r.seq || old.generation != r.generation {
        return Ok(());
    }
    let changed = printed(&old.document, "EngineVersion") != printed(d, "EngineVersion");
    if tracked(d) {
        if r.kind == "dbCluster" {
            let s = status(&old.document, now)?;
            if s != "available" {
                return Err(conflict(format!(
                    "The cluster {} is {s}; it can be modified only while available.",
                    r.name
                )));
            }
        } else if r.kind == "dbInstance" {
            instance_writable(db, &old, now, "modified")?
        }
        if changed {
            return Err(invalid(format!(
                "The simulator does not upgrade engine versions: EngineVersion of a {} record cannot be changed.",
                docdb(&old.document)
            )));
        }
    }
    if aurora_tracked(d) {
        let s = aurora_status(&old.document, now)?;
        let (kind, code) = match r.kind.as_str() {
            "dbCluster" => ("cluster", "InvalidDBClusterStateFault"),
            "dbInstance" => ("instance", "InvalidDBInstanceStateFault"),
            _ => return Ok(()),
        };
        if s != "available" {
            return Err(fail(
                "conflict",
                code,
                format!(
                    "The DB {kind} {} is {s}; it can be modified only while available.",
                    r.name
                ),
            ));
        }
        if changed {
            return Err(invalid(format!(
                "The simulator does not upgrade Aurora engine versions: EngineVersion of an Aurora DB {kind} cannot be changed."
            )));
        }
        if kind == "cluster" {
            version(d)?
        }
    }
    Ok(())
}
