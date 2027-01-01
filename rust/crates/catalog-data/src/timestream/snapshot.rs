//! Results that are kept for their later pages and for repeated requests.
use rusqlite::{OptionalExtension, Transaction, params};
use tenka_sim_aws_catalog::{
    attach::refuse,
    authorize::internal,
    dispatch::Fields,
    raw::{Fault, Raw, json_object},
    references::Result,
    value::Failure,
};

/// Seconds that a result is kept.
const KEPT: i64 = 4 * 3600;
/// Seconds that the pages of a result can be read.
const PAGED: i64 = 3600;
/// Seconds that a client token gives the same result.
const REPEATED: i64 = 300;
/// How often one page can be read.
const USES: i64 = 5;
const PER_TEAM: i64 = 64;

pub(super) struct Asked<'a> {
    pub region: &'a str,
    pub principal: &'a str,
    /// The table of this generation.
    pub table: i64,
    pub statement: &'a str,
    pub client: &'a str,
    /// The page size, when the request has one.
    pub size: Option<usize>,
    pub now: i64,
}

pub(super) struct Snapshot {
    pub id: String,
    pub size: usize,
    pub offset: usize,
    pub reply: Fields,
}

fn invalid(message: &str) -> Failure {
    Fault::invalid(message).into()
}

fn stored(reply: &str) -> Result<Fields> {
    Ok(json_object(reply.as_bytes()).map_err(|_| internal())?)
}

pub(super) fn forget(tx: &Transaction<'_>, now: i64) -> Result<()> {
    tx.execute(
        "DELETE FROM aws_timestream_queries WHERE created<=?",
        [now - KEPT],
    )?;
    Ok(())
}

/// The next page of a result. Reading it ends the pages before it.
pub(super) fn resume(tx: &Transaction<'_>, asked: &Asked<'_>, token: &str) -> Result<Snapshot> {
    struct Page {
        id: String,
        statement: String,
        made: i64,
        size: usize,
        reply: String,
        offset: usize,
        uses: i64,
        superseded: i64,
    }
    let found = tx
        .query_row(
            "SELECT q.id,q.statement,q.created,q.page_size,q.reply,p.offset_rows,p.uses,p.superseded FROM aws_timestream_pages p JOIN aws_timestream_queries q ON q.id=p.query_id WHERE p.token=? AND q.table_seq=? AND q.principal=?",
            params![token, asked.table, asked.principal],
            |row| {
                Ok(Page {
                    id: row.get(0)?,
                    statement: row.get(1)?,
                    made: row.get(2)?,
                    size: row.get::<_, i64>(3)?.unsigned_abs() as usize,
                    reply: row.get(4)?,
                    offset: row.get::<_, i64>(5)?.unsigned_abs() as usize,
                    uses: row.get(6)?,
                    superseded: row.get(7)?,
                })
            },
        )
        .optional()?;
    let Some(page) = found.filter(|page| {
        page.statement == asked.statement
            && asked.now < page.made + PAGED
            && page.uses < USES
            && page.superseded == 0
    }) else {
        return Err(invalid("Invalid pagination token.").into());
    };
    if asked.size.is_some_and(|size| size != page.size) {
        return Err(invalid("Use the original page size.").into());
    }
    tx.execute(
        "UPDATE aws_timestream_pages SET superseded=1 WHERE query_id=? AND offset_rows<?",
        params![page.id, page.offset as i64],
    )?;
    tx.execute(
        "UPDATE aws_timestream_pages SET uses=uses+1 WHERE token=?",
        [token],
    )?;
    Ok(Snapshot {
        id: page.id,
        size: page.size,
        offset: page.offset,
        reply: stored(&page.reply)?,
    })
}

/// The result that the client token of this request already has.
pub(super) fn repeat(tx: &Transaction<'_>, asked: &Asked<'_>) -> Result<Option<Snapshot>> {
    let found = tx
        .query_row(
            "SELECT id,statement,created,page_size,reply,table_seq FROM aws_timestream_queries WHERE region=? AND principal=? AND client=?",
            [asked.region, asked.principal, asked.client],
            |row| {
                Ok((
                    row.get::<_, String>(0)?,
                    row.get::<_, String>(1)?,
                    row.get::<_, i64>(2)?,
                    row.get::<_, i64>(3)?.unsigned_abs() as usize,
                    row.get::<_, String>(4)?,
                    row.get::<_, i64>(5)?,
                ))
            },
        )
        .optional()?;
    let Some((id, statement, made, size, reply, table)) = found else {
        return Ok(None);
    };
    if table != asked.table
        || statement != asked.statement
        || size != asked.size.unwrap_or(super::plan::ROWS)
        || asked.now >= made + REPEATED
    {
        return Err(invalid(
            "ClientToken does not match this query or is outside the retry window.",
        )
        .into());
    }
    Ok(Some(Snapshot {
        id,
        size,
        offset: 0,
        reply: stored(&reply)?,
    }))
}

impl Snapshot {
    pub fn rows(&self) -> Result<&[Raw]> {
        match self.reply.get("Rows") {
            Some(Raw::Array(rows)) => Ok(rows),
            _ => Err(internal().into()),
        }
    }

    pub fn keep(&self, tx: &Transaction<'_>, asked: &Asked<'_>, reply: &str) -> Result<()> {
        let count: i64 =
            tx.query_row("SELECT COUNT(*) FROM aws_timestream_queries", [], |row| {
                row.get(0)
            })?;
        if count >= PER_TEAM {
            return Err(refuse(
                "ThrottlingException",
                "The local team has 64 query snapshots.",
            )
            .into());
        }
        let client = match asked.client {
            "" => format!("local:{}", self.id),
            client => client.to_owned(),
        };
        tx.execute(
            "INSERT INTO aws_timestream_queries(id,table_seq,region,principal,statement,client,page_size,created,reply) VALUES(?,?,?,?,?,?,?,?,?)",
            params![
                self.id,
                asked.table,
                asked.region,
                asked.principal,
                asked.statement,
                client,
                self.size as i64,
                asked.now,
                reply
            ],
        )?;
        Ok(())
    }

    /// The token that already leads to the rows from this offset.
    pub fn token(&self, tx: &Transaction<'_>, offset: usize) -> Result<Option<String>> {
        Ok(tx
            .query_row(
                "SELECT token FROM aws_timestream_pages WHERE query_id=? AND offset_rows=?",
                params![self.id, offset as i64],
                |row| row.get(0),
            )
            .optional()?)
    }

    pub fn turn(&self, tx: &Transaction<'_>, offset: usize, token: &str) -> Result<()> {
        tx.execute(
            "INSERT INTO aws_timestream_pages(token,query_id,offset_rows) VALUES(?,?,?)",
            params![token, self.id, offset as i64],
        )?;
        Ok(())
    }
}
