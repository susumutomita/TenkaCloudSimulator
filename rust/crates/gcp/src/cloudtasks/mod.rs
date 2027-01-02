//! Cloud Tasks v2 metadata. The provider supplies an authorized project,
//! validated resource IDs, host time in milliseconds and Go-compatible specs.
//! Use one transaction per operation and roll it back on any error. Paging,
//! App Engine routing, view filtering and wire encoding belong to the caller.
use rusqlite::{OptionalExtension, Row, Transaction, params};
pub use tenka_sim_rules::gcp::cloudtasks::Limit;
use tenka_sim_rules::gcp::cloudtasks::{MAX_NAMES, MAX_QUEUES, NAME_WINDOW_MS};
mod queues;
pub use queues::{capabilities, handle, owns};

#[derive(Debug)]
pub enum Error {
    Sql(rusqlite::Error),
    MissingQueue,
    QueueExists,
    TooManyQueues(i64),
    MissingTask,
    NameTaken,
    Capacity(Limit),
    DamagedQueue(String),
    DamagedTask(String),
}

impl From<rusqlite::Error> for Error {
    fn from(error: rusqlite::Error) -> Self {
        Self::Sql(error)
    }
}
type Result<T> = std::result::Result<T, Error>;

/// Decode stored specs and attempt metadata with the provider's wire types.
/// A damaged queue may still be deleted, just as in Go.
pub trait Decoder {
    fn valid_queue(&self, spec: &str) -> bool;
    fn valid_task(&self, spec: &str, last: &str) -> bool;
}

pub struct Store<'a> {
    pub tx: &'a Transaction<'a>,
    pub project: &'a str,
    pub location: &'a str,
    pub decoder: &'a dyn Decoder,
}

pub struct Queue {
    seq: i64,
    pub id: String,
    pub spec: String,
    pub paused: bool,
    pub purged: i64,
}

pub struct QueueSpec {
    pub spec: String,
    pub burst: i64,
}

pub struct NewTask<'a> {
    pub id: &'a str,
    pub named: bool,
    pub scheduled_ms: i64,
    /// Serialized taskSpec without the request body.
    pub spec: &'a str,
    pub body: &'a [u8],
}

pub struct Task {
    seq: i64,
    pub id: String,
    pub created: i64,
    pub due: i64,
    pub first: i64,
    pub dispatches: i64,
    pub responses: i64,
    pub last: String,
    pub spec: String,
    pub body: Vec<u8>,
}

fn queue_row(r: &Row<'_>) -> rusqlite::Result<Queue> {
    Ok(Queue {
        seq: r.get(0)?,
        id: r.get(1)?,
        spec: r.get(2)?,
        paused: r.get(3)?,
        purged: r.get(4)?,
    })
}

fn task_row(r: &Row<'_>) -> rusqlite::Result<Task> {
    Ok(Task {
        seq: r.get(0)?,
        id: r.get(1)?,
        created: r.get(2)?,
        due: r.get(3)?,
        first: r.get(4)?,
        dispatches: r.get(5)?,
        responses: r.get(6)?,
        last: r.get(7)?,
        spec: r.get(8)?,
        body: r.get(9)?,
    })
}

impl Store<'_> {
    fn check_queue(&self, q: Queue) -> Result<Queue> {
        if !self.decoder.valid_queue(&q.spec) {
            return Err(Error::DamagedQueue(q.id));
        }
        Ok(q)
    }

    pub fn queue(&self, id: &str) -> Result<Queue> {
        let q=self.tx.query_row("SELECT seq,id,spec,paused,purged FROM gcp_cloudtasks_queues WHERE project=? AND location=? AND id=?",params![self.project,self.location,id],queue_row).optional()?.ok_or(Error::MissingQueue)?;
        self.check_queue(q)
    }

    pub fn queues(&self) -> Result<Vec<Queue>> {
        let mut stmt=self.tx.prepare("SELECT seq,id,spec,paused,purged FROM gcp_cloudtasks_queues WHERE project=? AND location=? ORDER BY id")?;
        stmt.query_map([self.project, self.location], queue_row)?
            .map(|q| self.check_queue(q?))
            .collect()
    }

    /// For PATCH, merge the field mask with queue(id) in this transaction
    /// before passing the normalized replacement here.
    pub fn save_queue(
        &self,
        id: &str,
        spec: QueueSpec,
        create_only: bool,
        now: i64,
    ) -> Result<Queue> {
        match self.queue(id) {
            Ok(_) if create_only => return Err(Error::QueueExists),
            Ok(q) => {
                self.tx.execute(
                    "UPDATE gcp_cloudtasks_queues SET spec=?,tokens=min(tokens,?) WHERE seq=?",
                    params![spec.spec, spec.burst, q.seq],
                )?;
            }
            Err(Error::MissingQueue) => {
                let count = self.tx.query_row(
                    "SELECT count(*) FROM gcp_cloudtasks_queues WHERE project=?",
                    [self.project],
                    |r| r.get(0),
                )?;
                if count >= MAX_QUEUES {
                    return Err(Error::TooManyQueues(count));
                }
                self.tx.execute("INSERT INTO gcp_cloudtasks_queues(project,location,id,spec,tokens,refilled) VALUES(?,?,?,?,?,?)",params![self.project,self.location,id,spec.spec,spec.burst,now])?;
            }
            Err(e) => return Err(e),
        }
        self.queue(id)
    }

    pub fn delete_queue(&self, id: &str) -> Result<()> {
        if self.tx.execute(
            "DELETE FROM gcp_cloudtasks_queues WHERE project=? AND location=? AND id=?",
            [self.project, self.location, id],
        )? == 0
        {
            return Err(Error::MissingQueue);
        }
        Ok(())
    }

    pub fn set_paused(&self, id: &str, paused: bool) -> Result<Queue> {
        let mut q = self.queue(id)?;
        self.tx.execute(
            "UPDATE gcp_cloudtasks_queues SET paused=? WHERE seq=?",
            params![paused, q.seq],
        )?;
        q.paused = paused;
        Ok(q)
    }

    pub fn purge(&self, id: &str, now: i64) -> Result<Queue> {
        let mut q = self.queue(id)?;
        self.end_tasks(q.seq, None, now)?;
        self.tx.execute(
            "UPDATE gcp_cloudtasks_queues SET purged=? WHERE seq=?",
            params![now, q.seq],
        )?;
        q.purged = now;
        Ok(q)
    }

    fn check_task(&self, t: Task) -> Result<Task> {
        if !self.decoder.valid_task(&t.spec, &t.last) {
            return Err(Error::DamagedTask(t.id));
        }
        Ok(t)
    }

    fn load_task(&self, seq: i64, id: &str) -> Result<Task> {
        let t = self
            .tx
            .query_row(
                "SELECT seq,id,created,due,first,dispatches,responses,last,spec,body
            FROM gcp_cloudtasks_tasks WHERE queue=? AND id=?",
                params![seq, id],
                task_row,
            )
            .optional()?
            .ok_or(Error::MissingTask)?;
        self.check_task(t)
    }

    pub fn task(&self, queue: &str, id: &str) -> Result<Task> {
        self.load_task(self.queue(queue)?.seq, id)
    }

    pub fn tasks(&self, queue: &str) -> Result<Vec<Task>> {
        let seq = self.queue(queue)?.seq;
        let mut stmt = self.tx.prepare(
            "SELECT seq,id,created,due,first,dispatches,responses,last,spec,body
            FROM gcp_cloudtasks_tasks WHERE queue=? ORDER BY id",
        )?;
        stmt.query_map([seq], task_row)?
            .map(|t| self.check_task(t?))
            .collect()
    }

    /// Call only after validating the application region and schedule.
    pub fn create_task(&self, queue: &str, t: NewTask<'_>, now: i64) -> Result<Task> {
        let seq = self.queue(queue)?.seq;
        let taken: bool = self.tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM gcp_cloudtasks_tasks WHERE queue=?1 AND id=?2)
            OR EXISTS(SELECT 1 FROM gcp_cloudtasks_names WHERE queue=?1 AND id=?2 AND ended>?3)",
            params![seq, t.id, now - NAME_WINDOW_MS],
            |r| r.get(0),
        )?;
        if taken {
            return Err(Error::NameTaken);
        }
        let size = (t.spec.len() + t.body.len()) as i64;
        for limit in [Limit::Queue, Limit::Project] {
            let usage = |r: &Row<'_>| Ok((r.get(0)?, r.get(1)?));
            let (count,bytes)=match limit {
                Limit::Queue=>self.tx.query_row("SELECT count(*),coalesce(sum(bytes),0) FROM gcp_cloudtasks_tasks WHERE queue=?",[seq],usage)?,
                Limit::Project=>self.tx.query_row("SELECT count(*),coalesce(sum(bytes),0) FROM gcp_cloudtasks_tasks
                    WHERE queue IN (SELECT seq FROM gcp_cloudtasks_queues WHERE project=?)",[self.project],usage)?,
            };
            if !limit.fits(count, bytes, size) {
                return Err(Error::Capacity(limit));
            }
        }
        self.tx.execute("INSERT INTO gcp_cloudtasks_tasks(queue,id,named,bytes,created,due,spec,body) VALUES(?,?,?,?,?,?,?,?)",
            params![seq,t.id,t.named,size,now,now.max(t.scheduled_ms),t.spec,t.body])?;
        self.load_task(seq, t.id)
    }

    pub fn delete_task(&self, queue: &str, id: &str, now: i64) -> Result<()> {
        let seq = self.queue(queue)?.seq;
        let t = self.load_task(seq, id)?;
        self.end_tasks(seq, Some(t.seq), now)
    }

    fn end_tasks(&self, queue: i64, task: Option<i64>, now: i64) -> Result<()> {
        self.tx.execute("INSERT OR REPLACE INTO gcp_cloudtasks_names(queue,id,ended)
            SELECT queue,id,?1 FROM gcp_cloudtasks_tasks WHERE named=1 AND queue=?2 AND (?3 IS NULL OR seq=?3)",params![now,queue,task])?;
        self.tx.execute(
            "DELETE FROM gcp_cloudtasks_tasks WHERE queue=?1 AND (?2 IS NULL OR seq=?2)",
            params![queue, task],
        )?;
        self.tx.execute(
            "DELETE FROM gcp_cloudtasks_names WHERE queue=? AND ended<=?",
            params![queue, now - NAME_WINDOW_MS],
        )?;
        self.tx.execute("DELETE FROM gcp_cloudtasks_names WHERE queue=?1 AND seq<=(
            SELECT seq FROM gcp_cloudtasks_names WHERE queue=?1 ORDER BY seq DESC LIMIT 1 OFFSET ?2)",params![queue,MAX_NAMES])?;
        Ok(())
    }
}
