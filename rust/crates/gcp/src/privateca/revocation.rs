//! Revoked certificates and the lists of them that an authority signs.
use super::certificates::certificate;
use super::policy::read;
use super::store::*;
use super::x509::{List, Revoked};
use super::*;

const UNSPECIFIED: &str = "REVOCATION_REASON_UNSPECIFIED";
/// With the codes of RFC 5280.
const REASONS: [(&str, u8); 9] = [
    (UNSPECIFIED, 0),
    ("KEY_COMPROMISE", 1),
    ("CERTIFICATE_AUTHORITY_COMPROMISE", 2),
    ("AFFILIATION_CHANGED", 3),
    ("SUPERSEDED", 4),
    ("CESSATION_OF_OPERATION", 5),
    ("CERTIFICATE_HOLD", 6),
    ("PRIVILEGE_WITHDRAWN", 9),
    ("ATTRIBUTE_AUTHORITY_COMPROMISE", 10),
];
const NAMES: &[&str] = &{
    let mut names = [""; REASONS.len()];
    let mut i = 0;
    while i < names.len() {
        names[i] = REASONS[i].0;
        i += 1;
    }
    names
};

const LIFETIME: i64 = 7 * 24 * 3600;
const INTERVAL: i64 = 24 * 3600 * 1_000_000;
/// Lists of one authority, and of all.
const KEPT: i64 = 100;
const KEPT_OF_ALL: i64 = 500;

pub(super) fn revoke(c: &Call<'_>) -> Result<Value> {
    let fields: Fields = &[("reason", message::Kind::Enum("reason", NAMES))];
    let given: Map<String, Value> = read(c, "RevokeCertificateRequest", fields)?;
    let reason = given.get("reason").and_then(Value::as_str);
    let reason = reason.unwrap_or(UNSPECIFIED).to_owned();
    let ids = &c.call.ids;
    c.transact(|m| {
        let tx = m.transaction();
        let mut stored = certificate(tx, ids)?;
        if stored.revoked.is_some() {
            return Err(precondition(format!(
                "The certificate {} is already revoked.",
                stored.id
            )));
        }
        stored.updated = c.micros();
        tx.execute(
            "UPDATE gcp_ca_certificates SET revoked=?, reason=?, updated=?1 WHERE seq=?3",
            params![stored.updated, reason, stored.seq],
        )?;
        stored.revoked = Some((stored.updated, reason));
        let reply = stored.reply(ids)?;
        let mut a = authority(tx, &[&ids[..2], &[stored.authority]].concat())?;
        if a.publishes {
            issue(m, &mut a, c.now)?;
        }
        Ok(reply)
    })
}

/// Signs the next revocation list of an authority.
fn issue(m: &Material<'_>, a: &mut Authority, now: i128) -> Result<()> {
    let tx = m.transaction();
    let entries = tx
        .prepare("SELECT serial, revoked, reason FROM gcp_ca_certificates WHERE authority=? AND revoked IS NOT NULL AND expires>? ORDER BY revoked, seq")?
        .query_and_then([a.seq, micros(now)], |r| {
            let serial = x509::unhex(&r.get::<_, String>(0)?).ok_or("a stored serial number")?;
            let reason: String = r.get(2)?;
            let code = REASONS.iter().find(|(name, _)| *name == reason);
            let at: i64 = r.get(1)?;
            Ok(Revoked { serial, at: at.div_euclid(1_000_000), reason: code.map_or(0, |(_, code)| *code) })
        })?
        .collect::<Result<Vec<_>>>()?;
    a.last_list += 1;
    let start = now.div_euclid(SECOND) as i64;
    let list = List {
        number: a.last_list,
        this_update: start,
        next_update: start + LIFETIME,
        entries,
    };
    let signed = list.sign(&a.chain[0], &a.key(m)?)?;
    tx.execute(
        "INSERT INTO gcp_ca_crls(authority, number, list, created) VALUES(?,?,?,?)",
        params![a.seq, a.last_list, signed, micros(now)],
    )?;
    // An authority whose current list goes here gets a new one when it is read.
    tx.execute(
        "DELETE FROM gcp_ca_crls WHERE authority=? AND number<=? OR seq<=(SELECT max(seq) FROM gcp_ca_crls)-?",
        [a.seq, a.last_list - KEPT, KEPT_OF_ALL],
    )?;
    a.save(tx)
}

/// The lists of the authority in the path by their IDs, the oldest first. It
/// makes the one that is due since the last request. An ID is the number with a
/// fixed length, so that the IDs sort as the numbers do: the API names no form
/// for either.
fn lists(c: &Call<'_>) -> Result<Vec<(String, Value)>> {
    c.transact(|m| {
        let tx = m.transaction();
        let mut a = authority(tx, &c.call.ids[..3])?;
        if a.state == DELETED {
            return Ok(vec![]);
        }
        if a.publishes && a.state != AWAITING {
            let last: Option<i64> = tx.query_row(
                "SELECT max(created) FROM gcp_ca_crls WHERE authority=?",
                [a.seq],
                |r| r.get(0),
            )?;
            if last.unwrap_or_default() <= c.micros() - INTERVAL {
                issue(m, &mut a, c.now)?;
            }
        }
        let names: BTreeMap<String, String> = tx
            .prepare("SELECT serial, id FROM gcp_ca_certificates WHERE authority=? AND revoked IS NOT NULL")?
            .query_map([a.seq], |r| Ok((r.get(0)?, r.get(1)?)))?
            .collect::<rusqlite::Result<_>>()?;
        tx.prepare("SELECT number, list, created FROM gcp_ca_crls WHERE authority=? ORDER BY number")?
            .query_and_then([a.seq], |r| {
                let (number, raw): (i64, Vec<u8>) = (r.get(0)?, r.get(1)?);
                let id = format!("{number:08x}");
                Ok((id.clone(), shown(&a, &names, (number, &id), &raw, r.get(2)?)?))
            })?
            .collect()
    })
}

fn shown(
    a: &Authority,
    names: &BTreeMap<String, String>,
    (number, id): (i64, &str),
    raw: &[u8],
    created: i64,
) -> Result<Value> {
    let item = |entry: &Revoked| {
        let serial = x509::hex(&entry.serial);
        let reason = REASONS.iter().find(|(_, code)| *code == entry.reason);
        let mut item = json!({
            "hexSerialNumber": serial,
            "revocationReason": reason.map_or(UNSPECIFIED, |(name, _)| name),
        });
        // An expired certificate may be gone, but not from the older lists.
        if let Some(id) = names.get(&serial) {
            let ids = [&a.ids[..2], std::slice::from_ref(id)].concat();
            item["certificate"] = name(CERTIFICATE, &ids).into();
        }
        item
    };
    let revoked: Vec<Value> = List::parse(raw)?.entries.iter().map(item).collect();
    let state = if number == a.last_list {
        "ACTIVE"
    } else {
        "SUPERSEDED"
    };
    Ok(json!({
        "name": format!("{}/certificateRevocationLists/{id}", a.name()),
        "sequenceNumber": number.to_string(), "revisionId": id, "state": state,
        "createTime": at(created), "updateTime": at(created),
        "revokedCertificates": revoked, "pemCrl": x509::encode("X509 CRL", raw),
    }))
}

pub(super) fn get(c: &Call<'_>) -> Result<Value> {
    let wanted = &c.call.ids[3];
    let found = lists(c)?.into_iter().find(|(id, _)| id == wanted);
    found.map(|(_, list)| list).ok_or_else(|| {
        let authority = name(AUTHORITY, &c.call.ids);
        not_found(&format!("{authority}/certificateRevocationLists/{wanted}"))
    })
}

pub(super) fn list(c: &Call<'_>) -> Result<Value> {
    listed(c, "certificateRevocationLists", lists(c)?)
}
