//! Archives of a vault.
use super::{
    Ruled, authorize, blob, expire, identifier, invalid, job::timestamp, limit, marked, millis,
    printable, room, tree, vault,
};
use rusqlite::{Transaction, params};
use serde_json::json;
use tenka_sim_aws_catalog::{
    attach::{Input, refuse, reply, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    references::Result,
    store::{Row, write},
};

const PER_VAULT: i64 = 100;
const ID: usize = 138;

/// What the request says about the bytes that it carries.
fn verified(body: &[u8], sent: &str, linear: &str, description: &str) -> Ruled<String> {
    if body.is_empty() {
        return Err(invalid("An archive holds at least 1 byte."));
    }
    let hash = tree::hash(body);
    if sent.is_empty() {
        return Err(refuse(
            "MissingParameterValueException",
            "Required parameter missing: x-amz-sha256-tree-hash",
        ));
    }
    if !sent.eq_ignore_ascii_case(&hash) {
        return Err(invalid(format!("Checksum mismatch: expected {hash}")));
    }
    if !linear.is_empty() && !linear.eq_ignore_ascii_case(&tree::linear(body)) {
        return Err(invalid(
            "x-amz-content-sha256 is not the SHA-256 hash of the request body.",
        ));
    }
    printable("x-amz-archive-description", description)?;
    Ok(hash)
}

pub(super) fn upload(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let arn = authorize(q)?;
    let body = blob(input, "body");
    let headers = q.call.request.headers();
    let linear = headers
        .get("x-amz-content-sha256")
        .map(|value| String::from_utf8_lossy(value.as_bytes()))
        .unwrap_or_default();
    let description = text(q.input, "archiveDescription");
    let hash = verified(&body, text(q.input, "checksum"), &linear, description)?;
    let (id, now) = (identifier(q, ID)?, millis(q));
    let region = &q.call.region;
    let tx = mutation::begin(q.call.request, q.db)?;
    vault(&tx, &arn)?;
    expire(&tx, region, now)?;
    let held: i64 = tx.query_row(
        "SELECT count(*) FROM aws_glacier_archives WHERE vault=?",
        [&arn],
        |row| row.get(0),
    )?;
    if held >= PER_VAULT {
        return Err(limit(
            "The simulator stores at most 100 archives per vault.",
        ));
    }
    room(&tx, region, body.len())?;
    let seq = write::next_seq(&tx)?;
    tx.execute(
        "INSERT INTO aws_glacier_archives(id, vault, region, seq, description, created, size, tree_hash, body) VALUES(?,?,?,?,?,?,?,?,?)",
        params![id, arn, region, seq, description, timestamp(now)?, body.len() as i64, hash, body],
    )?;
    marked(&tx, &arn)?;
    mutation::commit(q.call.request, tx)?;
    let location = format!(
        "/{}/vaults/{}/archives/{id}",
        q.env.account,
        text(q.input, "vaultName")
    );
    reply(
        q,
        &json!({"location": location, "checksum": hash, "archiveId": id}),
    )
}

/// An archive that is not in the vault, deleted or never stored, is no error.
pub(super) fn delete(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let arn = authorize(q)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    vault(&tx, &arn)?;
    let removed = tx.execute(
        "DELETE FROM aws_glacier_archives WHERE vault=? AND id=?",
        [&arn, text(q.input, "archiveId")],
    )?;
    if removed > 0 {
        marked(&tx, &arn)?;
    }
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}

/// A vault goes only without an archive and without a write since its last
/// inventory.
pub(super) fn deletable(
    _: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    row: &mut Row,
) -> Result<()> {
    let (archives, written): (i64, i64) = tx.query_row(
        "SELECT (SELECT count(*) FROM aws_glacier_archives WHERE vault=?1),
 (SELECT count(*) FROM aws_glacier_vault_writes WHERE vault=?1)",
        [&row.arn],
        |found| Ok((found.get(0)?, found.get(1)?)),
    )?;
    if archives > 0 || written > 0 {
        return Err(invalid(format!(
            "Vault not empty or recently written to: {}. In the simulator, delete its archives and then initiate an inventory-retrieval job.",
            row.arn
        ))
        .into());
    }
    Ok(())
}
