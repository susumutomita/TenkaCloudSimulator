//! The cached answers and the recent invalidations. They are in temporary
//! tables of the connection, so a restart empties them.
use crate::front::Result;
use rusqlite::{OptionalExtension, Row, Transaction, params};
use tenka_sim_rules::gcp::mediacdn::cache::{
    Entry, Invalidation, MOST_BYTES, MOST_ENTRIES, MOST_INVALIDATIONS,
};

/// What an origin answered.
pub struct Answer {
    pub status: u16,
    /// The ID of the origin.
    pub origin: String,
    pub data: Vec<u8>,
    pub kind: String,
    /// With its quotation marks.
    pub etag: String,
    /// Seconds since 1970.
    pub updated: i64,
}

/// An answer with the times, in nanoseconds since 1970, between which it stays.
pub struct Kept {
    pub answer: Answer,
    pub filled: i64,
    pub expires: i64,
}

/// A request to a service as the cache knows it.
pub struct Place<'a> {
    pub service: i64,
    pub key: &'a [u8],
    pub host: &'a str,
    pub path: &'a str,
}

fn open(tx: &Transaction<'_>) -> rusqlite::Result<()> {
    tx.execute_batch(
        "CREATE TEMP TABLE IF NOT EXISTS gcp_edge_answers(
 seq INTEGER PRIMARY KEY, used INTEGER NOT NULL, service INTEGER NOT NULL, key BLOB NOT NULL, host TEXT NOT NULL, path TEXT NOT NULL,
 filled INTEGER NOT NULL, expires INTEGER NOT NULL, size INTEGER NOT NULL, status INTEGER NOT NULL, origin TEXT NOT NULL,
 kind TEXT NOT NULL, etag TEXT NOT NULL, updated INTEGER NOT NULL, data BLOB NOT NULL, UNIQUE(service, key));
CREATE TEMP TABLE IF NOT EXISTS gcp_edge_invalidations(service INTEGER NOT NULL, at INTEGER NOT NULL)",
    )
}

fn kept(row: &Row<'_>) -> rusqlite::Result<(i64, Kept)> {
    let answer = Answer {
        status: row.get(3)?,
        origin: row.get(4)?,
        kind: row.get(5)?,
        etag: row.get(6)?,
        updated: row.get(7)?,
        data: row.get(8)?,
    };
    let kept = Kept {
        answer,
        filled: row.get(1)?,
        expires: row.get(2)?,
    };
    Ok((row.get(0)?, kept))
}

const USE: &str = "(SELECT coalesce(max(used), 0) + 1 FROM temp.gcp_edge_answers)";

/// The fresh answer to a request.
pub fn get(tx: &Transaction<'_>, place: &Place<'_>, now: i64) -> Result<Option<Kept>> {
    open(tx)?;
    let found = tx
        .query_row(
            "SELECT seq, filled, expires, status, origin, kind, etag, updated, data FROM temp.gcp_edge_answers WHERE service=? AND key=?",
            params![place.service, place.key],
            kept,
        )
        .optional()?;
    let Some((seq, kept)) = found else {
        return Ok(None);
    };
    if now >= kept.expires {
        tx.execute("DELETE FROM temp.gcp_edge_answers WHERE seq=?", [seq])?;
        return Ok(None);
    }
    tx.execute(
        &format!("UPDATE temp.gcp_edge_answers SET used={USE} WHERE seq=?"),
        [seq],
    )?;
    Ok(Some(kept))
}

/// Stores an answer. The answers that were not used for the longest time make
/// room for it. The key and the path count too: they come from the client and
/// can be longer than the body.
pub fn put(tx: &Transaction<'_>, place: &Place<'_>, kept: &Kept) -> Result<()> {
    let answer = &kept.answer;
    let size = answer.data.len()
        + answer.kind.len()
        + answer.etag.len()
        + place.key.len()
        + place.host.len()
        + place.path.len();
    let size = size as i64;
    if size > MOST_BYTES {
        return Ok(());
    }
    tx.execute(
        &format!("INSERT OR REPLACE INTO temp.gcp_edge_answers(used, service, key, host, path, filled, expires, size, status, origin, kind, etag, updated, data) VALUES({USE},?,?,?,?,?,?,?,?,?,?,?,?,?)"),
        params![
            place.service,
            place.key,
            place.host,
            place.path,
            kept.filled,
            kept.expires,
            size,
            answer.status,
            answer.origin,
            answer.kind,
            answer.etag,
            answer.updated,
            answer.data
        ],
    )?;
    tx.execute(
        "DELETE FROM temp.gcp_edge_answers WHERE seq IN (SELECT seq FROM
 (SELECT seq, row_number() OVER newest AS place, sum(size) OVER newest AS bytes FROM temp.gcp_edge_answers WINDOW newest AS (ORDER BY used DESC))
 WHERE place>? OR bytes>?)",
        [MOST_ENTRIES, MOST_BYTES],
    )?;
    Ok(())
}

/// Removes what a deleted service had.
pub fn forget(tx: &Transaction<'_>, service: i64) -> Result<()> {
    open(tx)?;
    for table in ["answers", "invalidations"] {
        tx.execute(
            &format!("DELETE FROM temp.gcp_edge_{table} WHERE service=?"),
            [service],
        )?;
    }
    Ok(())
}

/// Removes the answers of a service that an invalidation means, and returns
/// false beyond the documented rate.
pub fn invalidate(
    tx: &Transaction<'_>,
    service: i64,
    what: &Invalidation<'_>,
    now: i64,
) -> Result<bool> {
    const MINUTE: i64 = 60_000_000_000;
    open(tx)?;
    tx.execute(
        "DELETE FROM temp.gcp_edge_invalidations WHERE service=? AND at<=?",
        [service, now - MINUTE],
    )?;
    let recent: i64 = tx.query_row(
        "SELECT count(*) FROM temp.gcp_edge_invalidations WHERE service=?",
        [service],
        |r| r.get(0),
    )?;
    if recent >= MOST_INVALIDATIONS {
        return Ok(false);
    }
    tx.execute(
        "INSERT INTO temp.gcp_edge_invalidations VALUES(?,?)",
        [service, now],
    )?;
    let mut statement = tx.prepare(
        "SELECT seq, host, path, status, origin, kind FROM temp.gcp_edge_answers WHERE service=?",
    )?;
    let mut rows = statement.query([service])?;
    let mut removed: Vec<i64> = Vec::new();
    while let Some(row) = rows.next()? {
        let text = |at| row.get_ref(at)?.as_str().map_err(rusqlite::Error::from);
        let kind = text(5)?.split(';').next().unwrap_or_default();
        let media =
            tenka_sim_wire::local::content_type(kind).map_or_else(String::new, |(kind, _)| kind);
        let entry = Entry {
            host: text(1)?,
            path: text(2)?,
            status: row.get(3)?,
            origin: text(4)?,
            media: &media,
        };
        if what.removes(&entry) {
            removed.push(row.get(0)?);
        }
    }
    for seq in removed {
        tx.execute("DELETE FROM temp.gcp_edge_answers WHERE seq=?", [seq])?;
    }
    Ok(true)
}
