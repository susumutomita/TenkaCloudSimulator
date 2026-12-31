//! Transaction-scoped storage for Cloud Scheduler. The caller decodes and
//! validates Go jobSpec JSON and resolves cron instants before writing.
use rusqlite::{OptionalExtension, Row, Transaction, params};
use tenka_sim_rules::gcp::cloudscheduler::{Failure, Lifecycle, can_create};

#[derive(Debug)]
pub enum Error {
    Storage(rusqlite::Error),
    Job(Failure),
}

impl From<rusqlite::Error> for Error {
    fn from(error: rusqlite::Error) -> Self {
        Self::Storage(error)
    }
}

impl From<Failure> for Error {
    fn from(error: Failure) -> Self {
        Self::Job(error)
    }
}

type Result<T> = std::result::Result<T, Error>;

pub struct Jobs<'a> {
    pub project: &'a str,
    pub location: &'a str,
}

#[derive(Clone, Copy)]
pub enum Kind {
    PubSub = 0,
    AppEngine = 1,
}

pub struct Spec<'a> {
    pub kind: Kind,
    pub json: &'a str,
}

pub struct Job {
    pub id: String,
    pub spec: String,
    pub lifecycle: Lifecycle,
    pub last: i64,
    pub status: String,
}

const SELECT: &str =
    "SELECT id,spec,updated,paused,forced,next,due,started,attempt,tries,retries,last,status
    FROM gcp_cloudscheduler_jobs WHERE project=? AND location=?";

fn read(row: &Row<'_>) -> rusqlite::Result<Job> {
    Ok(Job {
        id: row.get(0)?,
        spec: row.get(1)?,
        lifecycle: Lifecycle {
            updated: row.get(2)?,
            paused: row.get(3)?,
            forced: row.get(4)?,
            next: row.get(5)?,
            due: row.get(6)?,
            started: row.get(7)?,
            attempt: row.get(8)?,
            tries: row.get(9)?,
            retries: row.get(10)?,
        },
        last: row.get(11)?,
        status: row.get(12)?,
    })
}

impl Jobs<'_> {
    pub fn get(&self, tx: &Transaction<'_>, id: &str) -> Result<Job> {
        Ok(tx
            .query_row(
                &format!("{SELECT} AND id=?"),
                [self.project, self.location, id],
                read,
            )
            .optional()?
            .ok_or(Failure::Missing)?)
    }

    pub fn list(&self, tx: &Transaction<'_>) -> Result<Vec<Job>> {
        let mut statement = tx.prepare(&format!("{SELECT} ORDER BY id"))?;
        let rows = statement.query_map([self.project, self.location], read)?;
        Ok(rows.collect::<rusqlite::Result<_>>()?)
    }

    pub fn create(
        &self,
        tx: &Transaction<'_>,
        id: &str,
        spec: Spec<'_>,
        now: i64,
        next: i64,
    ) -> Result<Job> {
        let (count,taken) = tx.query_row(
            "SELECT count(*),coalesce(max(location=? AND id=?),0) FROM gcp_cloudscheduler_jobs WHERE project=?",
            [self.location,id,self.project], |row| Ok((row.get(0)?,row.get(1)?)))?;
        can_create(count, taken)?;
        let state = Lifecycle::new(now, next);
        tx.execute("INSERT INTO gcp_cloudscheduler_jobs(project,location,id,kind,spec,updated,next,due,attempt)
            VALUES(?,?,?,?,?,?,?,?,?)",params![self.project,self.location,id,spec.kind as i64,spec.json,state.updated,state.next,state.due,state.attempt])?;
        self.get(tx, id)
    }

    pub fn set_paused(
        &self,
        tx: &Transaction<'_>,
        id: &str,
        paused: bool,
        next: i64,
    ) -> Result<Job> {
        let state = self.get(tx, id)?.lifecycle.set_paused(paused, next)?;
        self.save(tx, id, state, None)
    }

    /// The caller passes the validated, merged spec and the version it read.
    pub fn patch(
        &self,
        tx: &Transaction<'_>,
        id: &str,
        spec: Spec<'_>,
        expected: i64,
        now: i64,
        next: i64,
    ) -> Result<Job> {
        let state = self.get(tx, id)?.lifecycle.patch(expected, now, next)?;
        self.save(tx, id, state, Some(spec))
    }

    fn save(
        &self,
        tx: &Transaction<'_>,
        id: &str,
        state: Lifecycle,
        spec: Option<Spec<'_>>,
    ) -> Result<Job> {
        tx.execute(
            "UPDATE gcp_cloudscheduler_jobs SET kind=coalesce(?,kind),spec=coalesce(?,spec),
             updated=?,paused=?,next=?,due=?,started=?,attempt=?,tries=?,retries=?
             WHERE project=? AND location=? AND id=?",
            params![
                spec.as_ref().map(|s| s.kind as i64),
                spec.map(|s| s.json),
                state.updated,
                state.paused,
                state.next,
                state.due,
                state.started,
                state.attempt,
                state.tries,
                state.retries,
                self.project,
                self.location,
                id
            ],
        )?;
        self.get(tx, id)
    }

    pub fn delete(&self, tx: &Transaction<'_>, id: &str) -> Result<()> {
        if tx.execute(
            "DELETE FROM gcp_cloudscheduler_jobs WHERE project=? AND location=? AND id=?",
            [self.project, self.location, id],
        )? == 0
        {
            return Err(Failure::Missing.into());
        }
        Ok(())
    }
}
