//! Transactional Dataflow metadata for an already authorized project.
//! No submission, worker, or storage access. Wire adapters own JSON decoding.
use rusqlite::{OptionalExtension, Result, Row, Transaction, params};
use tenka_sim_rules::gcp::dataflow::{self, List};

pub struct Summary {
    pub location: String,
    pub id: String,
    pub name: String,
    pub state: String,
    pub created: String,
    pub updated: String,
    pub started: String,
}

fn summary(row: &Row<'_>) -> Result<Summary> {
    Ok(Summary {
        location: row.get(0)?,
        id: row.get(1)?,
        name: row.get(2)?,
        state: row.get(3)?,
        created: row.get(4)?,
        updated: row.get(5)?,
        started: row.get(6)?,
    })
}

pub struct Page {
    pub jobs: Vec<Summary>,
    pub next_key: Option<String>,
}

// Go orders UNKNOWN by id alone. ALL groups unfinished jobs first and
// uses completion time for finished jobs. The cursor need not still exist.
const LIST: &str = r"
WITH jobs AS (
 SELECT location,id,name,state,created,updated,started,
        CASE WHEN ?4=0 THEN id
             WHEN ended='' THEN '1'||created||id
             ELSE '0'||ended||id END AS sort_key
 FROM gcp_dataflow_jobs
 WHERE project=?1 AND (?2='' OR location=?2) AND (?3='' OR name=?3)
   AND (?4<>2 OR ended<>'') AND (?4<>3 OR ended='')
)
SELECT * FROM jobs WHERE ?5 IS NULL OR sort_key<?5
ORDER BY sort_key DESC LIMIT ?6";

pub fn list(
    tx: &Transaction<'_>,
    project: &str,
    query: &List<'_>,
    after: Option<&str>,
) -> Result<Page> {
    // The rules cap pages at 100. Bind the extra lookahead row as a SQLite INTEGER.
    let limit = match query.size {
        1..=100 => query.size as i64 + 1,
        _ => return Err(rusqlite::Error::InvalidQuery),
    };
    let mut statement = tx.prepare(LIST)?;
    let mut rows = statement.query(params![
        project,
        query.location,
        query.name,
        query.filter as u8,
        after,
        limit,
    ])?;
    let mut jobs = Vec::new();
    let mut next_key = None;
    while let Some(row) = rows.next()? {
        jobs.push(summary(row)?);
        if jobs.len() == query.size {
            let key = row.get(7)?;
            if rows.next()?.is_some() {
                next_key = Some(key);
            }
            break;
        }
    }
    Ok(Page { jobs, next_key })
}

pub struct Job {
    pub summary: Summary,
    pub spec: String,
    pub messages: String,
    pub metrics: String,
    seq: i64,
}

const GET: &str = r"
SELECT location,id,name,state,created,updated,started,spec,messages,metrics,seq
FROM gcp_dataflow_jobs WHERE project=?1 AND location=?2 AND id=?3";

pub fn get(tx: &Transaction<'_>, project: &str, location: &str, id: &str) -> Result<Option<Job>> {
    tx.query_row(GET, (project, location, id), |row| {
        Ok(Job {
            summary: summary(row)?,
            spec: row.get(7)?,
            messages: row.get(8)?,
            metrics: row.get(9)?,
            seq: row.get(10)?,
        })
    })
    .optional()
}

const CANCEL: &str = r"
UPDATE gcp_dataflow_jobs
SET state=?1, updated=?2, ended=CASE WHEN ?3 THEN ?2 ELSE ended END,
    messages=json_insert(messages,'$[#]',json_object(
      'id',printf('m%04d',json_array_length(messages)+1),'time',?2,
      'messageText',?4,'messageImportance','JOB_MESSAGE_BASIC'))
WHERE seq=?5 AND state=?6
RETURNING messages";

pub enum Cancellation {
    Accepted(Box<Job>),
    AlreadyEnded(String),
}

/// Pass the validated row read by get in this transaction. The caller supplies
/// a UTC timestamp with six fractional digits and commits before notification.
pub fn cancel(tx: &Transaction<'_>, mut job: Job, now: &str) -> Result<Cancellation> {
    let change = match dataflow::cancel(&job.summary.state) {
        Ok(Some(change)) => change,
        Ok(None) => return Ok(Cancellation::Accepted(Box::new(job))),
        Err(reason) => return Ok(Cancellation::AlreadyEnded(reason)),
    };
    job.messages = tx.query_row(
        CANCEL,
        params![
            change.state,
            now,
            change.finished,
            change.message,
            job.seq,
            job.summary.state,
        ],
        |row| row.get(0),
    )?;
    job.summary.state = change.state.into();
    job.summary.updated = now.into();
    Ok(Cancellation::Accepted(Box::new(job)))
}
