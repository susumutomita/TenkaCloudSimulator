//! What a build needs from outside this crate. The host gives a `Config` in
//! the extensions of each request. Without one, builds are interpreted and
//! only the local database has projects.
use super::{Build, settings::Settings};
use http::Extensions;
use rusqlite::{Connection, Transaction};
use std::{
    collections::BTreeSet,
    sync::{Arc, LazyLock, Mutex, MutexGuard},
};
use tenka_sim_aws_catalog::{
    attach::{Allows, Platform, internal},
    dispatch::Fields,
    value::Failure,
};
use tenka_sim_rules::aws::codebuild::source::WORKER;

/// For whom a port works: the Region, the other services of this process, and
/// what the host put into the request, such as the operator who signed it.
#[derive(Clone, Copy)]
pub struct Caller<'a> {
    pub region: &'a str,
    pub platform: &'a dyn Platform,
    pub extensions: &'a Extensions,
}

impl Caller<'_> {
    /// What the policy of a service role allows. None when the role does not
    /// exist or does not trust CodeBuild.
    pub fn policy(&self, tx: &Transaction<'_>, role: &str) -> Result<Option<Allows>, Failure> {
        match &Config::of(self.extensions).roles {
            Some(roles) => roles.policy(*self, tx, role),
            None => self
                .platform
                .service_role(tx, role, "codebuild.amazonaws.com"),
        }
    }
}

/// The one store that owns the projects, when that is not the database of this
/// process. It is never a fallback.
pub trait Projects: Send + Sync {
    /// The project as BatchGetProjects shows it, or none.
    fn project(&self, caller: Caller<'_>, name: &str) -> Result<Option<Fields>, Failure>;
}

/// Reads exactly one S3 object as the service role of the project.
pub trait Sources: Send + Sync {
    /// The object, or none when the role cannot read it. A failure of the
    /// store ends the transaction, so no build gets a misleading status.
    fn object(
        &self,
        caller: Caller<'_>,
        tx: &Transaction<'_>,
        role: &str,
        bucket: &str,
        key: &str,
    ) -> Result<Option<Vec<u8>>, Failure>;
}

/// An event in the log of a build. It carries only what the service knows:
/// never the output, the commands or the variables of the build.
#[derive(Clone, Copy, Debug)]
pub struct LogEvent<'a> {
    pub role: &'a str,
    pub group: &'a str,
    pub stream: &'a str,
    pub status: &'a str,
}

/// Writes one event after the transaction of the build has committed.
pub type Emit = Box<dyn FnOnce(&Connection) + Send>;

pub trait Logs: Send + Sync {
    /// Check as the service role that the event can be written. None when the
    /// role may not write it.
    fn prepare(
        &self,
        caller: Caller<'_>,
        tx: &Transaction<'_>,
        event: LogEvent<'_>,
    ) -> Result<Option<Emit>, Failure>;
}

/// Where the policy of a service role comes from, when that is not the IAM of
/// this process.
pub trait Roles: Send + Sync {
    /// None when the role does not exist or does not trust CodeBuild.
    fn policy(
        &self,
        caller: Caller<'_>,
        tx: &Transaction<'_>,
        role: &str,
    ) -> Result<Option<Allows>, Failure>;
}

/// A build for the isolated worker. Only the worker may run what the source
/// holds, and the host calls it while no request holds the database.
#[derive(Debug)]
pub struct Job {
    pub region: String,
    pub id: String,
    /// When the build ends unless the worker answers before.
    pub end: i64,
    /// The script and the source, or none when they are too much.
    pub archive: Option<Vec<u8>>,
    pub has_install: bool,
}

/// How the worker ended. A status that is not one of a shell is `Lost`.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Exit {
    Build(u8),
    /// The install commands failed, so the build commands never ran.
    Install(u8),
    Lost,
}

/// What an action of a pipeline sets for its build. Its artifacts replace the
/// source and the artifacts of the project.
#[derive(Clone, Debug, Default)]
pub struct Pipeline {
    pub name: String,
    /// The input artifact.
    pub bucket: String,
    pub key: String,
    /// The key of the output artifact in the bucket, or empty.
    pub output: String,
    /// The revision of the source in the input artifact, or empty.
    pub revision: String,
}

/// Runs once, after the end of a container build was stored.
pub type Done = Box<dyn FnOnce() + Send>;

/// A container build that was checked and can start.
pub trait Container: Send {
    /// Run the build of a committed admission. It goes on without the caller.
    fn launch(self: Box<Self>, region: &str, build: &Build, done: Option<Done>);
}

/// The local containers that run every build of this process, or none.
pub trait Containers: Send + Sync {
    /// Check that a container can run a build of the project. A member that
    /// would have no effect is refused.
    fn settle(
        &self,
        project: &Fields,
        input: &Fields,
        pipeline: Option<&Pipeline>,
    ) -> Result<Settings, Failure>;
    /// Take a place for a build. True when it waits for its turn.
    fn reserve(&self, caller: Caller<'_>, id: &str) -> Result<bool, Failure>;
    /// Give the place back of a build that was not stored.
    fn release(&self, id: &str);
    /// End the container of a build that was stopped.
    fn stop(&self, id: &str);
}

/// A file or a directory of a source.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct File {
    pub path: String,
    pub mode: u32,
    pub directory: bool,
    pub data: Vec<u8>,
    /// The target of a symbolic link, which only a clone of a repository has.
    pub link: String,
}

/// The repositories that the operator connected.
pub trait Repositories: Send + Sync {
    /// A full clone at a commit, with paths below its top.
    fn clone_at(
        &self,
        connection: &str,
        repository: &str,
        commit: &str,
    ) -> Result<Vec<File>, String>;
}

#[derive(Clone, Default)]
pub struct Config {
    pub projects: Option<Arc<dyn Projects>>,
    pub sources: Option<Arc<dyn Sources>>,
    pub logs: Option<Arc<dyn Logs>>,
    pub roles: Option<Arc<dyn Roles>>,
    /// Whether the host gives each request a `Handoff` and runs its job.
    pub worker: bool,
    pub containers: Option<Arc<dyn Containers>>,
    pub repositories: Option<Arc<dyn Repositories>>,
    /// The variables of a request that the history of a build keeps.
    pub history: BTreeSet<String>,
}

impl Config {
    /// The configuration that the host put into a request.
    pub fn of(extensions: &Extensions) -> &Self {
        static NONE: LazyLock<Config> = LazyLock::new(Config::default);
        extensions.get::<Arc<Self>>().map_or(&NONE, |config| config)
    }
}

/// The place where a request leaves the build that the host has to run before
/// it answers.
#[derive(Clone, Default)]
pub struct Handoff(Arc<Mutex<Option<Job>>>);

impl Handoff {
    fn slot(&self) -> MutexGuard<'_, Option<Job>> {
        self.0.lock().unwrap_or_else(|lock| lock.into_inner())
    }
    pub(super) fn give(&self, job: Job) {
        *self.slot() = Some(job);
    }
    pub fn take(&self) -> Option<Job> {
        self.slot().take()
    }
    /// Whether the request still has to wait for its build, so that its answer
    /// is not the last one.
    pub fn waits(extensions: &Extensions) -> bool {
        let handoff = extensions.get::<Self>();
        handoff.is_some_and(|handoff| handoff.slot().is_some())
    }
}

/// The job that the host ran for this request, which is served once more to
/// store the result and to answer.
#[derive(Clone, Debug)]
pub struct Ran {
    pub id: String,
    pub end: i64,
    pub exit: Exit,
}

/// The S3 store of this process, read as the service role of the project.
pub struct LocalSources;

impl Sources for LocalSources {
    fn object(
        &self,
        caller: Caller<'_>,
        tx: &Transaction<'_>,
        role: &str,
        bucket: &str,
        key: &str,
    ) -> Result<Option<Vec<u8>>, Failure> {
        let arn = format!("arn:aws:s3:::{bucket}/{key}");
        let Some(allows) = caller.policy(tx, role)? else {
            return Ok(None);
        };
        if !allows("s3:GetObject", &arn) {
            return Ok(None);
        }
        let limit = i64::try_from(WORKER.archive).map_err(|_| internal())?;
        caller
            .platform
            .object(tx, caller.region, bucket, key, limit)
    }
}
