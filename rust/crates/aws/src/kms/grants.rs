//! Local KMS grants are bound to the IAM role incarnation. The caller
//! authorizes the operation and owns the encompassing key transaction.
use super::{Error, Input, Result, store};
use rusqlite::{OptionalExtension, Transaction, params};
use serde_json::{Value, json};
use tenka_sim_core::{
    Host,
    id::{random_hex, random_text},
};
use tenka_sim_rules::{aws::ACCOUNT, roles};
mod page;
#[cfg(test)]
mod tests;
mod token;

const INVALID_ID: Error = Error("InvalidGrantIdException", "Invalid local grant identifier.");
const NO_ROLE: Error = Error("NotFoundException", "The grantee role does not exist.");

fn role_name(arn: &str) -> Result<&str> {
    arn.strip_prefix(roles::PREFIX)
        .filter(|s| roles::role_name(s))
        .ok_or_else(Error::invalid)
}

fn valid_id(s: &str) -> bool {
    s.len() == 64 && s.bytes().all(|b| matches!(b,b'0'..=b'9'|b'a'..=b'f'))
}

pub fn run(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    id: &str,
    op: &str,
    input: &Input,
) -> Result<Value> {
    match op {
        "CreateGrant" => create(tx, host, region, id, input),
        "ListGrants" => page::list(tx, region, id, input),
        "RevokeGrant" => revoke(tx, region, id, &input.grant_id),
        _ => Err(Error::invalid()),
    }
}

fn create(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    id: &str,
    input: &Input,
) -> Result<Value> {
    let role_name = role_name(&input.grantee_principal)?;
    if input.operations != ["DescribeKey"]
        || input.name.len() > 256
        || !input
            .name
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b":/_-".contains(&b))
    {
        return Err(Error::invalid());
    }
    match store::read(tx, region, id)?.state.as_str() {
        "PendingDeletion" => return Err(store::invalid_state()),
        "Enabled" => {}
        _ => return Err(Error("DisabledException", "The KMS key is disabled.")),
    }
    let role = crate::roles::get(tx, role_name).map_err(|e| {
        if e.code == "NoSuchEntity" {
            NO_ROLE
        } else {
            Error::internal()
        }
    })?;
    if role.arn() != input.grantee_principal {
        return Err(NO_ROLE);
    }
    let previous: Option<(String, f64)> = if input.name.is_empty() {
        None
    } else {
        tx.query_row("SELECT grant_id,created FROM aws_kms_grants WHERE region=? AND key_id=? AND role_id=? AND name=?",
            params![region,id,role.id,input.name],|r|Ok((r.get(0)?,r.get(1)?))).optional()?
    };
    let (grant, created) = if let Some(pair) = previous.filter(|(g, _)| !g.is_empty()) {
        pair
    } else {
        let count: i64 = tx.query_row(
            "SELECT count(*) FROM aws_kms_grants WHERE region=? AND key_id=?",
            [region, id],
            |r| r.get(0),
        )?;
        if count >= 50_000 {
            return Err(Error(
                "LimitExceededException",
                "The KMS grants-per-key limit was reached.",
            ));
        }
        let grant = random_hex::<32>(host).map_err(|_| Error::internal())?;
        let created = host.unix_millis() as f64 / 1000.0;
        store::write(
            tx,
            "INSERT INTO aws_kms_grants(region,key_id,grant_id,role_arn,role_id,name,created) VALUES(?,?,?,?,?,?,?)",
            params![
                region,
                id,
                grant,
                input.grantee_principal,
                role.id,
                input.name,
                created
            ],
        )?;
        (grant, created)
    };
    if !valid_id(&grant) || created <= 0.0 || !created.is_finite() {
        return Err(Error::internal());
    }
    let exact:bool=tx.query_row("SELECT EXISTS(SELECT 1 FROM aws_kms_grants WHERE region=? AND key_id=? AND grant_id=? AND role_arn=? AND role_id=? AND name=? AND created=?)",
        params![region,id,grant,input.grantee_principal,role.id,input.name,created],|r|r.get(0))?;
    if !exact {
        return Err(Error::internal());
    }
    let token = token::Signer::load(tx)?.seal(
        token::GRANT,
        &token::Grant {
            region: region.into(),
            key: id.into(),
            grant: grant.clone(),
            nonce: random_text(host).map_err(|_| Error::internal())?,
        },
    )?;
    Ok(json!({"GrantId":grant,"GrantToken":token}))
}

fn revoke(tx: &Transaction<'_>, region: &str, id: &str, grant: &str) -> Result<Value> {
    if !valid_id(grant) {
        return Err(INVALID_ID);
    }
    store::read(tx, region, id)?;
    let exists = || {
        tx.query_row("SELECT EXISTS(SELECT 1 FROM aws_kms_grants WHERE region=? AND key_id=? AND grant_id=?)",[region,id,grant],|r|r.get::<_,bool>(0))
    };
    if !exists()? {
        return Err(Error(
            "NotFoundException",
            "The grant does not exist on this KMS key.",
        ));
    }
    store::write(
        tx,
        "DELETE FROM aws_kms_grants WHERE region=? AND key_id=? AND grant_id=?",
        [region, id, grant],
    )?;
    if exists()? {
        return Err(Error::internal());
    }
    Ok(Value::Null)
}

/// Called after authentication, explicit-deny handling and re-reading the
/// current role. A token never identifies a principal or overrides denial.
pub fn allows(
    tx: &Transaction<'_>,
    region: &str,
    id: &str,
    role_id: &str,
    tokens: &[String],
    implicit_deny: bool,
) -> Result<bool> {
    if tokens.len() > 10 {
        return Err(Error::invalid());
    }
    if !tokens.is_empty() {
        let signer = token::Signer::load(tx)?;
        for value in tokens {
            let grant = signer.grant(value, region, id)?;
            let live:i64=tx.query_row("SELECT count(*) FROM aws_kms_grants WHERE region=? AND key_id=? AND role_id=? AND grant_id=?",
                [region,id,role_id,&grant],|r|r.get(0))?;
            if live != 1 {
                return Ok(false);
            }
        }
    }
    if !implicit_deny {
        return Ok(true);
    }
    Ok(tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_kms_grants WHERE region=? AND key_id=? AND role_id=?)",
        [region, id, role_id],
        |r| r.get(0),
    )?)
}
