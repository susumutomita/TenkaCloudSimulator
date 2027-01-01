//! Client tokens. A repeated token gives the first answer and changes nothing.
use super::{conflict, state::millis};
use rusqlite::{OptionalExtension, Transaction, params};
use sha2::{Digest, Sha256};
use tenka_sim_aws_catalog::{
    attach::internal,
    dispatch::Fields,
    lookup::Lookup,
    raw::{self, Raw},
    references::Result,
};

const LIFE_MS: i64 = 60 * 60 * 1000;

/// A digest of the request without its token.
fn fingerprint(operation: &str, input: &Fields) -> Result<String> {
    let mut input = input.clone();
    input.remove("clientToken");
    let data = raw::encode(&Raw::Object(input)).map_err(|_| internal())?;
    let digest = Sha256::new()
        .chain_update(operation)
        .chain_update([0])
        .chain_update(data)
        .finalize();
    Ok(digest.iter().map(|byte| format!("{byte:02x}")).collect())
}

fn token<'a>(q: &Lookup<'a, '_, '_, '_>) -> Option<&'a str> {
    match q.input.get("clientToken") {
        Some(Raw::String(token)) => Some(token),
        _ => None,
    }
}

/// The answer that a repeated token already has. Every token that is over goes
/// first, so what is found has not ended.
pub fn replay(q: &Lookup<'_, '_, '_, '_>, tx: &Transaction<'_>) -> Result<Option<Fields>> {
    let Some(token) = token(q) else {
        return Ok(None);
    };
    tx.execute(
        "DELETE FROM aws_agentcore_tokens WHERE created_ms <= ?",
        [millis(q.env.now) - LIFE_MS],
    )?;
    let found = tx
        .query_row(
            "SELECT fingerprint, response FROM aws_agentcore_tokens WHERE region=? AND operation=? AND token=?",
            [&q.call.region, q.call.name, token],
            |row| Ok((row.get::<_, String>(0)?, row.get::<_, String>(1)?)),
        )
        .optional()?;
    let Some((known, answer)) = found else {
        return Ok(None);
    };
    if known != fingerprint(q.call.name, q.input)? {
        return Err(conflict(format!(
            "The client token {token} was used with different parameters."
        ))
        .into());
    }
    let answer = raw::json_object(answer.as_bytes()).map_err(|_| internal())?;
    Ok(Some(answer))
}

/// Keep the answer of a request that has a token.
pub fn remember(q: &Lookup<'_, '_, '_, '_>, tx: &Transaction<'_>, answer: &Fields) -> Result<()> {
    let Some(token) = token(q) else {
        return Ok(());
    };
    let data = raw::encode(&Raw::Object(answer.clone())).map_err(|_| internal())?;
    tx.execute(
        "INSERT INTO aws_agentcore_tokens(region, operation, token, fingerprint, response, created_ms) VALUES(?,?,?,?,?,?)",
        params![
            q.call.region,
            q.call.name,
            token,
            fingerprint(q.call.name, q.input)?,
            String::from_utf8(data).map_err(|_| internal())?,
            millis(q.env.now),
        ],
    )?;
    Ok(())
}
