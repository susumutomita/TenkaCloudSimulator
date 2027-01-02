//! The way on which the emulator's CloudFormation asks Tenka for custom resources: it
//! publishes to a topic, and a queue holds the messages until this process answers
//! each ResponseURL.
pub mod asks;
pub mod crew;
mod deployment;
mod domain;
mod function_url;
mod gateway;
pub mod notification_rule;
mod pipeline;
mod policies;
mod pool;
mod queue;
mod read;
pub mod request;
pub mod starter;
mod table_indexes;
mod target_tags;
pub mod types;
mod web_acl;
mod web_acl_logging;
mod work;
mod worker;

use crate::{
    clock::Ctx,
    emulator::Emulator,
    gate::Gate,
    grants::Grants,
    ports::{Names, Naming, Own, Policies},
    start::Start,
};
use anyhow::Result;
use crew::Crew;
use request::{Attributes, CustomRequest};
use std::{
    collections::{BTreeMap, BTreeSet},
    sync::{Arc, Mutex, MutexGuard, PoisonError},
    time::Duration,
};
use time::OffsetDateTime;
use tokio::sync::watch;
use work::Requests;

/// The name of the topic and of the queue.
pub const NAME: &str = "tenka-provision";
/// How long the queue hides a message from other readers. The reader renews it while
/// it works, so a message whose process ended comes back soon.
const HIDDEN: Duration = Duration::from_secs(30);

/// The notification rules of the pipelines of this simulator.
pub trait Rules: Sync + Send {
    fn provision(
        &self,
        channel: &Channel,
        ctx: &Ctx,
        region: &str,
        request: &CustomRequest,
        physical: &mut String,
    ) -> Result<Attributes>;
}

/// Tests use shorter ones.
#[derive(Clone, Copy, Debug)]
pub struct Times {
    /// For an answer that the emulator can still change.
    pub patience: Duration,
    /// For the work of one request.
    pub deadline: Duration,
    /// The AWS Emulator needs this time before it can take an answer. After an earlier
    /// one it sometimes never continues the stack, although it accepts the answer.
    pub pause: Duration,
    /// How long a reader of the queue has a message before it must renew it.
    pub hidden: Duration,
}

impl Default for Times {
    fn default() -> Self {
        Self {
            patience: Duration::from_secs(10),
            deadline: Duration::from_secs(5 * 60),
            pause: Duration::from_millis(500),
            hidden: HIDDEN,
        }
    }
}

/// What other parts give to the channel.
pub struct Parts {
    pub policies: Arc<dyn Policies>,
    pub names: Option<Arc<dyn Names>>,
    /// This simulator, if it serves CodePipeline itself.
    pub pipelines: Option<Own>,
    pub rules: Option<Arc<dyn Rules>>,
}

/// The web ACL that got its logging for a resource last, and when CloudFormation
/// asked for it.
#[derive(Clone, Debug)]
pub struct MadeLogging {
    pub acl: String,
    pub sent: OffsetDateTime,
}

#[derive(Default)]
pub struct State {
    /// The regions with a worker.
    serving: BTreeSet<String>,
    /// The regions whose queue `drain` has looked for, or still does.
    looked: BTreeSet<String>,
    requests: Requests,
    /// By stack and logical ID.
    pub logged: BTreeMap<String, MadeLogging>,
}

pub struct Channel {
    pub emulator: Arc<Emulator>,
    pub grants: Arc<Grants>,
    pub policies: Arc<dyn Policies>,
    pub names: Option<Arc<dyn Names>>,
    pub naming: Naming,
    pub pipelines: Option<Own>,
    pub rules: Option<Arc<dyn Rules>>,
    pub times: Times,
    /// Ends with the channel.
    pub ctx: Ctx,
    stop: watch::Sender<bool>,
    crew: Crew,
    pub(crate) opening: Gate,
    /// Held while the files of a bucket deployment are in memory.
    copying: Gate,
    pub(crate) state: Mutex<State>,
}

impl Channel {
    pub fn new(start: &Start, parts: Parts, times: Times) -> Arc<Self> {
        let (stop, stopped) = watch::channel(false);
        Arc::new(Self {
            emulator: start.emulator.clone(),
            grants: start.grants.clone(),
            policies: parts.policies,
            names: parts.names,
            naming: start.naming(),
            pipelines: parts.pipelines,
            rules: parts.rules,
            times,
            ctx: Ctx::until_stopped(start.stop.clone()).stopped_by(stopped),
            stop,
            crew: Crew::default(),
            opening: Gate::default(),
            copying: Gate::default(),
            state: Mutex::default(),
        })
    }

    pub(crate) fn state(&self) -> MutexGuard<'_, State> {
        self.state.lock().unwrap_or_else(PoisonError::into_inner)
    }

    /// Ends the work and waits for it.
    pub fn close(&self) {
        let state = self.state();
        self.stop.send_replace(true); // No worker starts after this.
        drop(state);
        self.crew.wait();
    }
}
