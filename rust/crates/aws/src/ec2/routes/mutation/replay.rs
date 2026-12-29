//! Keep only digests and the allocated ID, including after DeleteRouteTable.
use super::*;
use crate::parameters::wire::encode;
use serde::Serialize;
use sha2::{Digest, Sha256};

pub(super) struct Receipt {
    token: [u8; 32],
    request: [u8; 32],
}
impl Receipt {
    pub(super) fn new(q: &Create) -> Option<Self> {
        if q.token.is_empty() {
            return None;
        }
        // Go marshals struct fields in declaration order, then sorted tag keys.
        #[derive(Serialize)]
        struct Request<'a> {
            #[serde(rename = "VPC")]
            vpc: &'a str,
            #[serde(rename = "Tags")]
            tags: &'a BTreeMap<String, String>,
        }
        let data = encode(&Request {
            vpc: &q.vpc,
            tags: &q.tags,
        });
        Some(Self {
            token: Sha256::digest(q.token.as_bytes()).into(),
            request: Sha256::digest(data.as_bytes()).into(),
        })
    }

    fn saved(&self, tx: &Transaction<'_>, region: &str) -> Result<Option<(Vec<u8>, String)>> {
        Ok(tx.query_row("SELECT request_hash,route_table_id FROM aws_ec2_native_route_table_replay WHERE region=? AND token_hash=?",
            params![region,&self.token[..]],|r|Ok((r.get(0)?,r.get(1)?))).optional()?)
    }

    pub(super) fn lookup(
        &self,
        tx: &Transaction<'_>,
        region: &str,
        q: &Create,
        policy: &Snapshot,
    ) -> Result<Option<Network>> {
        let Some((hash, table)) = self.saved(tx, region)? else {
            if tx.query_row(
                "SELECT count(*) FROM aws_ec2_native_route_table_replay",
                [],
                |r| r.get::<_, i64>(0),
            )? >= 4096
            {
                return Err(Failure::invalid(
                    "RouteTableLimitExceeded",
                    "The local route table create-replay bound has been reached.",
                ));
            }
            return Ok(None);
        };
        if hash.len() != 32 || !id(&table, "rtb-") {
            return Err(internal());
        }
        q.authorize(region, policy, &table)?;
        if hash != self.request {
            return Err(Failure::invalid(
                "IdempotentParameterMismatch",
                "ClientToken already identifies a different route table request in this region.",
            ));
        }
        let row = read(tx, region, &table)?;
        if row.vpc_id != q.vpc || row.id == store::main_id("rtb-", region, &row.vpc_id) {
            return Err(internal());
        }
        Ok(Some(row))
    }

    pub(super) fn insert(&self, tx: &Transaction<'_>, region: &str, id: &str) -> Result<()> {
        let n=tx.execute("INSERT INTO aws_ec2_native_route_table_replay(region,token_hash,request_hash,route_table_id) VALUES(?,?,?,?)",
            params![region,&self.token[..],&self.request[..],id])?;
        if n != 1
            || !self
                .saved(tx, region)?
                .is_some_and(|(hash, saved)| hash == self.request && saved == id)
        {
            return Err(internal());
        }
        Ok(())
    }
}
