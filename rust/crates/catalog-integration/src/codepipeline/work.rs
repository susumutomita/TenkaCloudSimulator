//! What this process does beside the requests: it reads the repositories of
//! source actions and delivers events. No database is held meanwhile.
use super::{Result, broken, events::Events, job::Failed};
use crate::repositories::{Repositories, Unread};
use serde::{Deserialize, Serialize};
use serde_json::Value;
use std::{
    collections::{BTreeMap, BTreeSet, VecDeque},
    sync::{Arc, Mutex, MutexGuard},
};
use tenka_sim_aws_catalog::{
    raw::{Raw, encode},
    value::stamp,
};
use time::OffsetDateTime;

pub const NO_REPOSITORIES: &str = "The simulator was started without --code-connection.";

/// What a source action reads and where its artifact goes. It is part of the
/// stored action until the action ends.
#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(default)]
#[derive(Default)]
pub struct Fetch {
    /// The name of the connection.
    pub connection: String,
    pub arn: String,
    pub repository: String,
    pub branch: String,
    /// Empty for the tip of the branch.
    pub commit: String,
    pub clone: bool,
    pub artifact: String,
    pub bucket: String,
    pub key: String,
    /// The key of the source in the declaration that the action has.
    pub source: String,
}
impl Fetch {
    pub fn stored(&self) -> Value {
        serde_json::json!(self)
    }
    pub fn of(stored: &Value) -> Result<Self> {
        Self::deserialize(stored).map_err(|_| broken("invalid stored source action"))
    }
}

/// A source action whose repository is to be read.
#[derive(Clone, Debug)]
pub struct Order {
    pub region: String,
    /// The name of the pipeline.
    pub pipeline: String,
    /// The ID of the action.
    pub id: String,
    pub action: String,
    pub fetch: Fetch,
}

/// What a worker does for a pipeline.
pub enum Task {
    Read(Box<Order>),
    /// A build ended, so the pipeline goes on.
    Advance {
        region: String,
        pipeline: String,
    },
}

/// The commit of a source action.
pub struct Found {
    pub id: String,
    pub authored: String,
    pub message: String,
    /// The artifact.
    pub data: Vec<u8>,
}

/// What a repository answered to a source action.
pub struct Read {
    pub commit: std::result::Result<Found, Failed>,
    /// The branches and tags, if they were read.
    pub refs: Option<BTreeMap<String, String>>,
}

#[derive(Default)]
struct State {
    queued: VecDeque<Task>,
    /// The source actions of the queue and of the reads that go on.
    known: BTreeSet<String>,
    /// Something changed that an event can tell of.
    events: bool,
    /// What the log of the process is still to say.
    notes: Vec<String>,
}

/// The repositories of this process and the work that waits for them.
#[derive(Default)]
pub struct Sources {
    pub repositories: Option<Arc<dyn Repositories>>,
    /// Who is told of the changes of executions, stages and actions.
    pub events: Option<Box<dyn Events>>,
    state: Mutex<State>,
}

impl Sources {
    pub fn new(
        repositories: Option<Arc<dyn Repositories>>,
        events: Option<Box<dyn Events>>,
    ) -> Self {
        Self {
            repositories,
            events,
            state: Mutex::default(),
        }
    }

    fn lock(&self) -> MutexGuard<'_, State> {
        self.state.lock().unwrap_or_else(|e| e.into_inner())
    }

    /// Take the orders of a committed change. An action that this process
    /// already works on stays with that work.
    pub fn add(&self, orders: Vec<Order>) {
        let mut state = self.lock();
        state.events = true;
        for order in orders {
            if state.known.insert(order.id.clone()) {
                state.queued.push_back(Task::Read(Box::new(order)));
            }
        }
    }

    /// Let a pipeline go on after one of its builds ended.
    pub fn wake(&self, region: String, pipeline: String) {
        self.lock()
            .queued
            .push_back(Task::Advance { region, pipeline });
    }

    /// The next task. The work for an order ends with `done`.
    pub fn next(&self) -> Option<Task> {
        self.lock().queued.pop_front()
    }

    pub fn done(&self, order: &Order) {
        self.lock().known.remove(&order.id);
    }

    /// Keep a line for the log of the process.
    pub fn note(&self, line: String) {
        self.lock().notes.push(line);
    }

    pub fn notes(&self) -> Vec<String> {
        std::mem::take(&mut self.lock().notes)
    }

    /// Whether a change since the last call can have noted events.
    pub fn changed(&self) -> bool {
        std::mem::take(&mut self.lock().events)
    }

    /// Read the commit of a source action and prepare its artifact. This can
    /// take minutes.
    pub fn read(&self, fetch: &Fetch, log: &dyn Fn(&str)) -> Read {
        let mut refs = None;
        let commit = self
            .commit(fetch, &mut refs)
            .map_err(|unread| match unread {
                Unread::Refused(reason) => Failed {
                    code: "ConfigurationError",
                    message: reason,
                },
                Unread::Failed(reason) => {
                    log(&format!("A repository was not read: {reason}"));
                    Failed {
                        code: "JobFailed",
                        message: format!(
                            "The simulator could not read the repository {}.",
                            fetch.repository
                        ),
                    }
                }
            });
        Read { commit, refs }
    }

    fn commit(
        &self,
        fetch: &Fetch,
        seen: &mut Option<BTreeMap<String, String>>,
    ) -> std::result::Result<Found, Unread> {
        let Fetch {
            connection,
            repository,
            branch,
            ..
        } = fetch;
        // An earlier process with a connection can have left the action open.
        let source = self
            .repositories
            .as_ref()
            .ok_or_else(|| Unread::Refused(NO_REPOSITORIES.into()))?;
        let named = |unread| match unread {
            Unread::Refused(reason) => Unread::Refused(format!("[{repository}] {reason}")),
            failed => failed,
        };
        let mut id = fetch.commit.clone();
        if id.is_empty() {
            let refs = source.refs(connection, repository).map_err(named)?;
            let tip = refs.get(&format!("refs/heads/{branch}")).cloned();
            *seen = Some(refs);
            id = tip.ok_or_else(|| {
                Unread::Refused(format!("[{repository}] No branch {branch} was found."))
            })?;
        }
        let commit = source
            .commit(connection, repository, &id, !fetch.clone)
            .map_err(named)?;
        let data = if fetch.clone {
            reference(fetch, &id)?
        } else {
            commit.archive
        };
        Ok(Found {
            authored: stamp::format(whole_second(commit.authored)),
            message: commit.message,
            data,
            id,
        })
    }
}

fn whole_second(time: OffsetDateTime) -> OffsetDateTime {
    time.replace_nanosecond(0).unwrap_or(time)
}

/// The artifact of a full clone names the commit, and a build clones it.
fn reference(fetch: &Fetch, commit: &str) -> std::result::Result<Vec<u8>, Unread> {
    let text = |value: &str| encode(&Raw::String(value.into()));
    let member = |name: &str, value: &str| -> std::result::Result<String, Unread> {
        let value = text(value).map_err(|fault| Unread::Failed(fault.message))?;
        Ok(format!("\"{name}\":{}", String::from_utf8_lossy(&value)))
    };
    Ok(format!(
        "{{{},{},{},{}}}",
        member("ConnectionArn", &fetch.arn)?,
        member("FullRepositoryId", &fetch.repository)?,
        member("BranchName", &fetch.branch)?,
        member("CommitId", commit)?
    )
    .into_bytes())
}
