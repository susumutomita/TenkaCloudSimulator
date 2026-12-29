//! Match the lazy inventory schema, including retirement on lease changes.
use super::*;
use hmac::{Hmac, KeyInit, Mac};
use rusqlite::{OptionalExtension, params};
use sha2::Sha256;
use std::fmt::Write;
use tenka_sim_core::id;

const TABLES: &str = r#"
CREATE TABLE IF NOT EXISTS aws_ssm_inventory(
	region TEXT NOT NULL, instance TEXT NOT NULL, type TEXT NOT NULL,
	fence TEXT NOT NULL, nonce TEXT NOT NULL, attributes TEXT NOT NULL,
	content TEXT NOT NULL CHECK(length(CAST(content AS BLOB))<=524288),
	PRIMARY KEY(region,instance,type));
CREATE TRIGGER IF NOT EXISTS aws_ssm_inventory_lease_change
AFTER UPDATE OF record,lease ON aws_ec2_guest_leases
WHEN OLD.record IS NOT NEW.record OR OLD.lease IS NOT NEW.lease
BEGIN
	DELETE FROM aws_ssm_inventory WHERE region=OLD.region AND instance=OLD.instance;
	SELECT CASE WHEN EXISTS(SELECT 1 FROM aws_ssm_inventory WHERE region=OLD.region AND instance=OLD.instance)
		THEN RAISE(ABORT,'inventory retirement not acknowledged') END;
END;
CREATE TRIGGER IF NOT EXISTS aws_ssm_inventory_lease_delete
AFTER DELETE ON aws_ec2_guest_leases
BEGIN
	DELETE FROM aws_ssm_inventory WHERE region=OLD.region AND instance=OLD.instance;
	SELECT CASE WHEN EXISTS(SELECT 1 FROM aws_ssm_inventory WHERE region=OLD.region AND instance=OLD.instance)
		THEN RAISE(ABORT,'inventory retirement not acknowledged') END;
END;"#;

fn sql(_: rusqlite::Error) -> Failure {
    Failure::internal()
}

#[derive(PartialEq, Eq)]
struct Row {
    fence: String,
    nonce: String,
    attributes: String,
    content: String,
}

fn read(tx: &Transaction<'_>, node: &Node, name: &str) -> Result<Option<Row>> {
    let row = tx
        .query_row(
            "SELECT fence,nonce,attributes,content FROM aws_ssm_inventory
         WHERE region=? AND instance=? AND type=?",
            (&node.region, &node.instance, name),
            |r| {
                Ok(Row {
                    fence: r.get(0)?,
                    nonce: r.get(1)?,
                    attributes: r.get(2)?,
                    content: r.get(3)?,
                })
            },
        )
        .optional()
        .map_err(sql)?;
    if let Some(row) = &row {
        if row.fence != node.fence {
            return Err(rules::invalid_node());
        }
        if row.nonce.len() != 64 || !row.nonce.bytes().all(|b| b.is_ascii_hexdigit()) {
            return Err(Failure::internal());
        }
    }
    Ok(row)
}

fn check(tx: &Transaction<'_>, node: &Node) -> Result<()> {
    if node.plan.is_empty() || node.lease.is_empty() || !rules::valid_fence(&node.fence) {
        return Err(rules::invalid_node());
    }
    let current: bool = tx
        .query_row(
            "SELECT count(*)=1 FROM aws_ec2_guest_leases
        WHERE account=? AND region=? AND instance=? AND record=? AND lease=?",
            (
                ACCOUNT,
                &node.region,
                &node.instance,
                &node.record,
                &node.lease,
            ),
            |r| r.get(0),
        )
        .map_err(sql)?;
    if !current {
        return Err(rules::invalid_node());
    }
    let ready: bool = tx
        .query_row(
            "SELECT count(*)=1 FROM aws_ec2_instance_runtime
        WHERE region=? AND stack_id=? AND instance=? AND state='ready' AND plan=?",
            (&node.region, &node.deployment, &node.instance, &node.plan),
            |r| r.get(0),
        )
        .map_err(sql)?;
    if !ready {
        return Err(rules::invalid_node());
    }
    Ok(())
}

pub(super) fn apply(
    tx: &Transaction<'_>,
    host: &dyn Host,
    runtime: &dyn ManagedNodes,
    node: &Node,
    role: &str,
    op: &Operation,
) -> Result<Value> {
    check(tx, node)?;
    let before = match op {
        Operation::Put(_) => {
            tx.execute_batch(TABLES).map_err(sql)?;
            read(tx, node, op.name())?
        }
        Operation::List { .. } => {
            let exists: bool = tx
                .query_row(
                    "SELECT EXISTS(SELECT 1 FROM sqlite_schema
                   WHERE type='table' AND name='aws_ssm_inventory')",
                    [],
                    |r| r.get(0),
                )
                .map_err(sql)?;
            if exists {
                read(tx, node, op.name())?
            } else {
                None
            }
        }
    };
    match op {
        Operation::Put(item) => {
            write(tx, host, node, item, before.as_ref())?;
            if &runtime.current(tx, &node.region, &node.instance)? != node {
                return Err(rules::invalid_node());
            }
            check(tx, node)?;
            Ok(json!({}))
        }
        Operation::List { name, max, token } => page(node, role, name, *max, token, before),
    }
}

fn write(
    tx: &Transaction<'_>,
    host: &dyn Host,
    node: &Node,
    item: &Item,
    before: Option<&Row>,
) -> Result<()> {
    let (region, instance, name) = (&node.region, &node.instance, &item.type_name);
    if item.content.is_empty() {
        if let Some(old) = before {
            tx.execute(
                "DELETE FROM aws_ssm_inventory
                    WHERE region=? AND instance=? AND type=? AND fence=? AND nonce=?",
                (region, instance, name, &old.fence, &old.nonce),
            )
            .map_err(sql)?;
            if read(tx, node, name)?.is_some() {
                return Err(Failure::internal());
            }
        }
        return Ok(());
    }
    let attributes = encode(&item.validate(wire::valid_second(&item.capture_time))?);
    let content = encode(item);
    if before.is_some_and(|r| r.content == content && r.attributes == attributes) {
        return Ok(());
    }
    let mismatch: bool = tx
        .query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_ssm_inventory
            WHERE region=? AND type=? AND attributes<>?)",
            (region, name, &attributes),
            |r| r.get(0),
        )
        .map_err(sql)?;
    if mismatch {
        return Err(Failure::new(
            "ItemContentMismatchException",
            "Use the existing live custom inventory attribute names and spelling.",
        ));
    }
    let capacity = tx
        .query_row(
            "SELECT count(*),count(DISTINCT CASE WHEN region=? THEN type END),
             COALESCE(MAX(region=? AND type=?),0),
             COALESCE(sum(length(CAST(content AS BLOB))),0)
             FROM aws_ssm_inventory",
            (region, region, name),
            |r| {
                Ok(rules::Capacity {
                    snapshots: r.get::<_, u32>(0)? as usize,
                    regional_types: r.get::<_, u32>(1)? as usize,
                    known: r.get(2)?,
                    used: r.get::<_, u32>(3)? as usize,
                })
            },
        )
        .map_err(sql)?;
    capacity.check(before.map(|r| r.content.len()), content.len())?;
    let want = Row {
        fence: node.fence.clone(),
        nonce: id::random_hex::<32>(host).map_err(|_| Failure::internal())?,
        attributes,
        content,
    };
    tx.execute("INSERT INTO aws_ssm_inventory(region,instance,type,fence,nonce,attributes,content) VALUES(?,?,?,?,?,?,?)
      ON CONFLICT(region,instance,type) DO UPDATE SET nonce=excluded.nonce,
        attributes=excluded.attributes,content=excluded.content
      WHERE aws_ssm_inventory.fence=excluded.fence",
      params![region,instance,name,want.fence,want.nonce,want.attributes,want.content]).map_err(sql)?;
    if read(tx, node, name)? != Some(want) {
        return Err(Failure::internal());
    }
    Ok(())
}

fn page(
    node: &Node,
    role: &str,
    name: &str,
    max: usize,
    token: &str,
    row: Option<Row>,
) -> Result<Value> {
    let mut out = json!({"InstanceId":node.instance,"TypeName":name,"Entries":[]});
    let Some(row) = row else {
        return if token.is_empty() {
            Ok(out)
        } else {
            Err(rules::invalid_token())
        };
    };
    let item: Item = serde_json::from_str(&row.content).map_err(|_| Failure::internal())?;
    let attrs = item
        .validate(wire::valid_second(&item.capture_time))
        .map_err(|_| Failure::internal())?;
    if encode(&item) != row.content
        || item.type_name != name
        || item.content.is_empty()
        || encode(&attrs) != row.attributes
    {
        return Err(Failure::internal());
    }
    let cursor = |offset: usize| {
        let mut mac = Hmac::<Sha256>::new_from_slice(row.nonce.as_bytes())
            .expect("HMAC accepts any key size");
        let payload = encode(&[
            ACCOUNT,
            &node.region,
            &node.instance,
            &node.fence,
            role,
            name,
            &max.to_string(),
            &offset.to_string(),
        ]);
        mac.update(payload.as_bytes());
        let mut encoded = format!("{offset}.");
        for byte in mac.finalize().into_bytes() {
            write!(encoded, "{byte:02x}").unwrap();
        }
        encoded
    };
    let start = if token.is_empty() {
        0
    } else {
        token
            .split_once('.')
            .and_then(|(n, _)| n.parse::<usize>().ok())
            .filter(|i| {
                *i > 0
                    && *i < item.content.len()
                    && i.is_multiple_of(max)
                    && constant_time_eq::constant_time_eq(token.as_bytes(), cursor(*i).as_bytes())
            })
            .ok_or_else(rules::invalid_token)?
    };
    let end = (start + max).min(item.content.len());
    out["Entries"] = json!(&item.content[start..end]);
    out["SchemaVersion"] = json!(item.schema_version);
    out["CaptureTime"] = json!(item.capture_time);
    if end < item.content.len() {
        out["NextToken"] = json!(cursor(end))
    }
    Ok(out)
}
