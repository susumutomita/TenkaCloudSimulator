//! Runs the builds of CodeBuild that the catalog admits, until `close`.
use crate::{
    access::Order,
    builds::Setup,
    failure::{Cause, Halt},
    front::Front,
    host::Host,
    run::{Ledger, Run},
};
use std::{
    collections::BTreeMap,
    sync::{Arc, Mutex, MutexGuard},
};
use tenka_sim_aws_catalog::{
    attach::{internal, text},
    dispatch::Fields,
    raw::Raw,
    value::Failure,
};
use tenka_sim_catalog_compute::codebuild::{
    Build, Steps,
    container::{
        RoleSession,
        line::Line,
        settle::{self, Job, Offer},
    },
    limited,
    ports::{Caller, Container, Containers, Done, Pipeline, Repositories},
    settings::{Settings, Work},
};
use tokio::{
    runtime::Handle,
    sync::{Notify, watch},
};

struct Slot {
    halt: Arc<Halt>,
    turn: Arc<Notify>,
}

#[derive(Default)]
struct State {
    line: Line,
    active: BTreeMap<String, Slot>,
    closed: bool,
}

struct Inner {
    setup: Arc<Setup>,
    ledger: Arc<dyn Ledger>,
    repositories: Option<Arc<dyn Repositories>>,
    account: String,
    images: Vec<String>,
    runtime: Handle,
    state: Mutex<State>,
    /// The builds whose container is not gone.
    left: watch::Sender<usize>,
}

/// The container builds of this process.
#[derive(Clone)]
pub struct Builds(Arc<Inner>);

impl Inner {
    fn state(&self) -> MutexGuard<'_, State> {
        crate::log::lock(&self.state)
    }

    fn release(&self, id: &str) {
        let mut state = self.state();
        if state.active.remove(id).is_none() {
            return;
        }
        for next in state.line.release(id) {
            if let Some(slot) = state.active.get(&next) {
                slot.turn.notify_one();
            }
        }
        self.left.send_replace(state.active.len());
    }
}

/// Gives the place of a build back, however its task ends.
struct Release(Arc<Inner>, String);
impl Drop for Release {
    fn drop(&mut self) {
        self.0.release(&self.1);
    }
}

impl Builds {
    /// Call this in the runtime that runs the builds.
    pub fn new(
        setup: Arc<Setup>,
        ledger: Arc<dyn Ledger>,
        repositories: Option<Arc<dyn Repositories>>,
        account: &str,
    ) -> Self {
        Self(Arc::new(Inner {
            images: setup.image_names(),
            setup,
            ledger,
            repositories,
            account: account.into(),
            runtime: Handle::current(),
            state: Mutex::default(),
            left: watch::Sender::new(0),
        }))
    }

    /// End every build, and wait until the engine has removed its container.
    pub async fn close(&self) {
        {
            let mut state = self.0.state();
            state.closed = true;
            for slot in state.active.values() {
                slot.halt.end(Cause::Shutdown);
            }
        }
        let _ = self.0.left.subscribe().wait_for(|left| *left == 0).await;
    }
}

impl Containers for Builds {
    fn settle(
        &self,
        project: &Fields,
        input: &Fields,
        pipeline: Option<&Pipeline>,
    ) -> Result<Settings, Failure> {
        let offer = Offer {
            images: &self.0.images,
            privileged: self.0.setup.privileged,
        };
        let (job, limits, snapshot) = settle::settle(project, input, pipeline, offer)?;
        let front = self.0.setup.front().map_err(|_| internal())?.clone();
        Ok(Settings {
            work: Work::Contained(Box::new(Ready {
                builds: self.0.clone(),
                front,
                job,
            })),
            limits,
            snapshot,
        })
    }

    /// Admit a build before its row is visible, so that StopBuild always finds
    /// it.
    fn reserve(&self, caller: Caller<'_>, id: &str) -> Result<bool, Failure> {
        let mut state = self.0.state();
        if state.closed {
            return Err(internal());
        }
        let session = caller.extensions.get::<RoleSession>();
        let session = session.map_or("", |session| &session.0);
        let runs = state
            .line
            .admit(id, session)
            .map_err(|full| limited(full.to_string()))?;
        let slot = Slot {
            halt: Arc::default(),
            turn: Arc::default(),
        };
        if runs {
            slot.turn.notify_one();
        }
        state.active.insert(id.into(), slot);
        self.0.left.send_replace(state.active.len());
        Ok(!runs)
    }

    fn release(&self, id: &str) {
        self.0.release(id);
    }

    fn stop(&self, id: &str) {
        if let Some(slot) = self.0.state().active.get(id) {
            slot.halt.end(Cause::Stopped);
        }
    }
}

/// A build that was checked and can start.
struct Ready {
    builds: Arc<Inner>,
    front: Front,
    job: Job,
}

impl Container for Ready {
    fn launch(self: Box<Self>, region: &str, build: &Build, done: Option<Done>) {
        let Self { builds, front, job } = *self;
        let Steps::Contained(course) = &build.steps else {
            return builds.release(&build.id);
        };
        let slot = builds
            .state()
            .active
            .get(&build.id)
            .map(|slot| (slot.halt.clone(), slot.turn.clone()));
        let Some((halt, turn)) = slot else {
            return;
        };
        let empty = Fields::new();
        let logs = match build.snapshot.get("logs") {
            Some(Raw::Object(logs)) => logs,
            _ => &empty,
        };
        let arn = |kind: &str, name: &str| {
            format!(
                "arn:aws:codebuild:{region}:{}:{kind}/{name}",
                builds.account
            )
        };
        let order = Order {
            region: region.into(),
            account: builds.account.clone(),
            role: build.role().into(),
            project: build.project.clone(),
            id: build.id.clone(),
            image: job.image.clone(),
            group: text(logs, "groupName").into(),
            stream: text(logs, "streamName").into(),
            privileged: job.privileged,
        };
        let run = Run {
            stream: order.stream.clone(),
            host: Host::new(builds.setup.clone(), front, order),
            ledger: builds.ledger.clone(),
            repositories: builds.repositories.clone(),
            halt,
            region: region.into(),
            job,
            arn: arn("build", &build.id),
            project_arn: arn("project", &build.project),
            state: course.clone(),
            end: build.end,
            build: build.clone(),
            env: BTreeMap::new(),
            failed: false,
        };
        let release = Release(builds.clone(), build.id.clone());
        builds.runtime.spawn(async move {
            let _release = release;
            run.main(turn.notified()).await;
            if let Some(done) = done {
                // It starts the next action of a pipeline in the database.
                let _ = tokio::task::spawn_blocking(done).await;
            }
        });
    }
}
