//! Completed metadata operations share the resource transaction and sequence.
use super::*;
use rusqlite::{OptionalExtension, Transaction, params};
use tenka_sim_core::Host;

pub(in crate::catalog) const LIMIT: i32 = 10_000;

fn hex<const N: usize>(host: &dyn Host) -> Result<String> {
    tenka_sim_core::id::random_hex::<N>(host).map_err(|_| internal())
}

pub(in crate::catalog) fn generate(
    host: &dyn Host,
    op: &spec::Operation<'_>,
    body: &mut Value,
) -> Result<()> {
    if op.action == Action::Create {
        let s = hex::<16>(host)?;
        body["uid"] = format!(
            "{}-{}-4{}-a{}-{}",
            &s[..8],
            &s[8..12],
            &s[13..16],
            &s[17..20],
            &s[20..]
        )
        .into();
        if op.collection["Generate"]["state"] == "ACTIVE" {
            body["state"] = "ACTIVE".into();
        }
    }
    if op.collection["Generate"]["etag"] == "$etag" {
        body["etag"] = hex::<8>(host)?.into();
    }
    Ok(())
}

pub(in crate::catalog) fn get(tx: &Transaction<'_>, scope: &str, id: &str) -> Result<Value> {
    let name = format!("{scope}/operations/{id}");
    let data: String = tx.query_row(
        "SELECT document FROM gcp_catalog_operations WHERE api='dataplex' AND scope=? AND name=?",
        params![scope, name],
        |r| r.get(0),
    ).optional()?.ok_or_else(|| Failure(404, "NOT_FOUND", format!("Operation '{name}' was not found.")))?;
    serde_json::from_str(&data).map_err(|_| internal())
}

pub(in crate::catalog) fn complete(
    tx: &Transaction<'_>,
    host: &dyn Host,
    op: &spec::Operation<'_>,
    mut response: Value,
    dry: bool,
) -> Result<Value> {
    if op.method["response"] != "GoogleLongrunningOperation" || op.action == Action::Get {
        return Ok(response);
    }
    let scope = format!(
        "projects/{PROJECT}/locations/{}",
        op.location.ok_or_else(internal)?
    );
    let name = format!("{scope}/operations/operation-{}", hex::<10>(host)?);
    response["@type"] = if op.action == Action::Delete {
        "type.googleapis.com/google.protobuf.Empty".into()
    } else {
        format!(
            "type.googleapis.com/google.cloud.dataplex.v1.{}",
            op.collection["Message"].as_str().ok_or_else(internal)?
        )
        .into()
    };
    let result = json!({"name":name,"done":true,"response":response});
    if !dry {
        let seq = store::next(tx)?;
        let count: i64 = tx.query_row("SELECT count(*) FROM gcp_catalog_operations", [], |r| {
            r.get(0)
        })?;
        if count >= i64::from(LIMIT) {
            store::exactly_one(tx.execute(
                "DELETE FROM gcp_catalog_operations WHERE seq=
                (SELECT min(seq) FROM gcp_catalog_operations WHERE name NOT IN (SELECT operation FROM gcp_catalog_waiting))",
                [],
            )?)?;
        }
        store::exactly_one(tx.execute(
            "INSERT INTO gcp_catalog_operations(api,name,scope,document,seq) VALUES('dataplex',?,?,?,?)",
            params![name,scope,result.to_string(),seq],
        )?)?;
    }
    Ok(result)
}
