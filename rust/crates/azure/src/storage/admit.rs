//! The checks before an operation of Azure Table Storage.
use super::*;
use crate::OWNER;
use rusqlite::{Connection, Transaction};
use std::collections::BTreeMap;
use tenka_sim_rules::azure::ACCOUNT;

pub(crate) type Query = BTreeMap<String, String>;
pub(crate) fn header<'a>(r: &'a Input, k: &str) -> Result<Option<&'a str>> {
    let mut all = r.headers().get_all(k).iter();
    let v = all
        .next()
        .map(|v| v.to_str().map_err(|_| HEADER))
        .transpose()?;
    if all.next().is_some() {
        return Err(HEADER);
    }
    Ok(v)
}
pub(crate) fn decode(s: &str) -> Result<String> {
    if s.match_indices('%').any(|(i, _)| {
        !s.as_bytes()
            .get(i + 1..i + 3)
            .is_some_and(|b| b.iter().all(u8::is_ascii_hexdigit))
    }) {
        return Err(QUERY);
    }
    percent_encoding::percent_decode_str(s)
        .decode_utf8()
        .map(|s| s.into_owned())
        .map_err(|_| QUERY)
}

pub(crate) fn query(raw: &str) -> Result<Query> {
    if raw.contains(';') {
        return Err(QUERY);
    }
    decode(raw)?;
    let mut q = Query::new();
    for (k, v) in form_urlencoded::parse(raw.as_bytes()) {
        if q.insert(k.into_owned(), v.into_owned()).is_some() {
            return Err(QUERY);
        }
    }
    Ok(q)
}
/// Check the account, its owner and the size, then run the operation.
/// It says whether its writes are kept.
pub(crate) fn admit(
    db: &mut Connection,
    actor: &str,
    r: &Input,
    service: &Service,
    run: impl FnOnce(&Transaction<'_>, &str, Query) -> Result<(Reply, bool)>,
) -> Result<Reply> {
    if actor != OWNER {
        return Err(refuse(403, "AuthorizationFailure"));
    }
    if header(r, "x-ms-version")? != Some(service.version) {
        return Err(service.wrong_version);
    }
    if r.body().len() > service.limit {
        return Err(refuse(413, "RequestBodyTooLarge"));
    }
    let (account, path) = r
        .uri()
        .path()
        .strip_prefix('/')
        .and_then(|s| s.split_once('/'))
        .ok_or(MISSING)?;
    if account != ACCOUNT {
        return Err(MISSING);
    }
    let q = query(r.uri().query().unwrap_or_default())?;
    let tx = db.transaction()?;
    if !bound(&tx, service.scope)? {
        return Err(INTERNAL);
    }
    let (out, keep) = run(&tx, path, q)?;
    if keep {
        tx.commit()?
    } else {
        tx.rollback()?
    }
    Ok(out)
}
pub(crate) struct Service {
    pub version: &'static str,
    pub wrong_version: Error,
    /// The table that binds the state to the account.
    pub scope: &'static str,
    /// The greatest body in bytes.
    pub limit: usize,
}
