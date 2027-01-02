//! One offline repair transaction. Never called by startup or EC2 requests.
//! See internal/aws/ec2_native_vpc_main_repair.go.
use super::{
    Declarations, NATIVE, Network, Repair, TABLE, VPC, encode, main_id, main_table, read,
    verify_main,
};
use rusqlite::{Connection, Transaction, TransactionBehavior, params};
use serde::Serialize;
use sha2::{Digest, Sha256};
use std::collections::BTreeMap;

mod inspect;
#[cfg(test)]
mod tests;

pub const FORMAT: &str = "ec2-native-main-route/v1";
pub type Error = Box<dyn std::error::Error>;
pub type Result<T> = std::result::Result<T, Error>;

#[derive(Serialize, Debug)]
#[serde(rename_all = "camelCase")]
pub struct Plan {
    format: &'static str,
    pub status: &'static str,
    region: String,
    vpc_id: String,
    vpc_revision: i64,
    main_route_table_id: String,
    main_association_id: String,
    custom_route_table_ids: Vec<String>,
    extra_persisted_rows: u8,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub plan_digest: String,
}

impl Plan {
    pub fn json(&self) -> String {
        encode(self)
    }
}

struct Selection {
    plan: Plan,
    vpc: Network,
    tables: Vec<Network>,
}

fn refused(s: &str) -> Error {
    format!("legacy native main route repair refused: {s}").into()
}

pub fn validate(region: &str, vpc: &str) -> Result<()> {
    if region.len() > 64
        || !regex::Regex::new(r"^[a-z]{2}(?:-[a-z0-9]+)+-[0-9]+$")
            .expect("static main route region pattern")
            .is_match(region)
        || !vpc.strip_prefix("vpc-").is_some_and(|s| {
            s.len() == 17 && s.bytes().all(|c| matches!(c,b'0'..=b'9'|b'a'..=b'f'))
        })
    {
        return Err(refused("choose one exact region and native VPC ID"));
    }
    Ok(())
}

pub fn valid_digest(s: &str) -> bool {
    s.len() == 64 && s.bytes().all(|c| matches!(c,b'0'..=b'9'|b'a'..=b'f'))
}

pub fn plan(db: &mut Connection, region: &str, vpc: &str) -> Result<Plan> {
    let tx = db.transaction_with_behavior(TransactionBehavior::Deferred)?;
    let selected = inspect::select(&tx, region, vpc)?;
    tx.rollback()?;
    Ok(selected.plan)
}

type Witness = BTreeMap<(String, String), [u8; 32]>;
fn digest(kind: &str, owner: &str, revision: i64, doc: &str) -> [u8; 32] {
    Sha256::digest(encode(&(kind, owner, revision, doc))).into()
}
fn census(tx: &Transaction<'_>) -> Result<Witness> {
    let mut stmt = tx.prepare(
        "SELECT region,id,kind,stack_id,revision,document
        FROM aws_ec2_network_resources LIMIT 1001",
    )?;
    let mut rows = stmt.query([])?;
    let mut out = Witness::new();
    while let Some(row) = rows.next()? {
        let key = (row.get(0)?, row.get(1)?);
        let doc = row.get_ref(5)?.as_str()?;
        if out.len() >= 1000 || doc.len() > 128 << 10 || out.contains_key(&key) {
            return Err(refused("out-of-bounds network row census"));
        }
        out.insert(
            key,
            digest(
                row.get_ref(2)?.as_str()?,
                row.get_ref(3)?.as_str()?,
                row.get(4)?,
                doc,
            ),
        );
    }
    Ok(out)
}

// Keep SQLite diagnostics and the exact v1 column count for this offline
// migration. The ordinary service writer normalizes failures for HTTP.
fn persist(
    tx: &Transaction<'_>,
    row: &Network,
    expected: &mut Witness,
    create: bool,
) -> Result<()> {
    let doc = encode(row);
    let n = if create {
        tx.execute(
            "INSERT INTO aws_ec2_network_resources VALUES(?,?,?,?,?,?)",
            params![
                row.region,
                row.id,
                row.stack_id,
                row.kind,
                doc,
                row.revision
            ],
        )?
    } else {
        tx.execute(
            "UPDATE aws_ec2_network_resources SET document=?,revision=?
           WHERE region=? AND id=? AND stack_id=? AND revision=?",
            params![
                doc,
                row.revision,
                row.region,
                row.id,
                row.stack_id,
                row.revision - 1
            ],
        )?
    };
    if n != 1 {
        return Err("network write did not persist exactly one resource".into());
    }
    if !super::load(tx, &row.region, &row.id).is_ok_and(|stored| &stored == row) {
        return Err("network write readback differs".into());
    }
    expected.insert(
        (row.region.clone(), row.id.clone()),
        digest(&row.kind, &row.stack_id, row.revision, &doc),
    );
    Ok(())
}

pub fn apply(
    db: &mut Connection,
    region: &str,
    vpc: &str,
    plan_digest: &str,
    before: impl FnOnce(&Connection) -> Result<()>,
    check_commit: impl FnOnce(&Connection) -> Result<()>,
) -> Result<Plan> {
    if !valid_digest(plan_digest) {
        return Err("legacy native main route repair refused".into());
    }
    let tx = db.transaction_with_behavior(TransactionBehavior::Exclusive)?;
    before(&tx)?;
    let Selection {
        plan,
        mut vpc,
        tables,
    } = inspect::select(&tx, region, vpc)?;
    if plan.status != "ready" {
        return Err(refused("this write did not select an unmarked legacy VPC"));
    }
    let mut expected = census(&tx)?;
    vpc.main_route_table_id
        .clone_from(&plan.main_route_table_id);
    vpc.main_route_repair = Some(Repair {
        version: 1,
        plan_digest: plan_digest.into(),
    });
    vpc.revision = vpc
        .revision
        .checked_add(1)
        .ok_or_else(|| refused("unsupported native VPC generation"))?;
    persist(&tx, &vpc, &mut expected, false)?;
    for mut table in tables {
        table.cidr.clone_from(&vpc.cidr);
        table.revision += 1;
        persist(&tx, &table, &mut expected, false)?;
    }
    let main = Network {
        id: vpc.main_route_table_id.clone(),
        kind: TABLE.into(),
        region: region.into(),
        stack_id: NATIVE.into(),
        vpc_id: vpc.id.clone(),
        cidr: vpc.cidr.clone(),
        revision: 1,
        ..Default::default()
    };
    persist(&tx, &main, &mut expected, true)?;
    if !census(&tx).is_ok_and(|actual| actual == expected) {
        return Err(refused("final network rows differ from the plan"));
    }
    let bad = || refused("final ownership/projection was not verified");
    let mut verified = inspect::select(&tx, region, &vpc.id)
        .map_err(|_| bad())?
        .plan;
    if verified.status != "already-repaired"
        || verified.plan_digest != plan_digest
        || verified.custom_route_table_ids != plan.custom_route_table_ids
    {
        return Err(bad());
    }
    check_commit(&tx)?;
    tx.commit()?;
    verified.status = "applied";
    verified.extra_persisted_rows = 1;
    Ok(verified)
}
