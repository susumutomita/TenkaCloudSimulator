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

use tenka_sim_rules::gcp::cloudscheduler::{
    AppEngine, Configuration, PubSub, RetryConfig, Routing,
};

/// Response fields for the REST encoder. Status is stored as a JSON object,
/// and the shared encoder supplies the protobuf timestamp formatter.
#[derive(Debug)]
pub struct JobReply<'a> {
    pub name: String,
    pub schedule: &'a str,
    pub time_zone: &'a str,
    pub retry_config: RetryConfig,
    pub state: &'static str,
    pub user_update_time: String,
    pub description: Option<&'a str>,
    pub attempt_deadline: Option<std::time::Duration>,
    pub pubsub_target: Option<&'a PubSub>,
    pub app_engine_http_target: Option<AppEngine>,
    pub schedule_time: Option<String>,
    pub last_attempt_time: Option<String>,
    pub status: Option<&'a str>,
}

impl Jobs<'_> {
    pub fn parent(&self) -> String {
        format!(
            "projects/{}/locations/{}/jobs/",
            self.project, self.location
        )
    }

    /// Supply the resolved App Engine routing for reads, preserving the
    /// original stored target even when the resolved host has changed.
    pub fn reply<'a, E>(
        &self,
        job: &'a Job,
        config: &'a Configuration,
        stamp: impl Fn(i64) -> String,
        route: impl FnOnce(Option<&Routing>) -> std::result::Result<Routing, E>,
    ) -> std::result::Result<JobReply<'a>, E> {
        let mut app = config.app_engine_http_target.clone();
        if let Some(target) = &mut app {
            target.app_engine_routing = Some(route(target.app_engine_routing.as_ref())?);
        }
        Ok(JobReply {
            name: format!("{}{}", self.parent(), job.id),
            schedule: &config.schedule,
            time_zone: &config.time_zone,
            retry_config: config.retry_config,
            state: job.lifecycle.state(),
            user_update_time: stamp(job.lifecycle.updated),
            description: (!config.description.is_empty()).then_some(config.description.as_str()),
            attempt_deadline: config.attempt_deadline.filter(|d| !d.is_zero()),
            pubsub_target: config.pubsub_target.as_ref(),
            app_engine_http_target: app,
            schedule_time: job.lifecycle.schedule_time().map(&stamp),
            last_attempt_time: (job.last > 0).then(|| stamp(job.last)),
            status: (!job.status.is_empty()).then_some(job.status.as_str()),
        })
    }
}
