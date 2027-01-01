//! The way on which the emulator's CloudFormation asks Tenka for custom resources: it
//! publishes to a topic, and a queue holds the messages until this process answers
//! each ResponseURL.
pub mod asks;
pub mod request;
pub mod starter;
pub mod types;

use crate::{
    clock::Ctx,
    emulator::Emulator,
    gate::Gate,
    grants::Grants,
    ports::{Names, Naming, Own, Policies},
    start::Start,
};
use anyhow::Result;
use request::{Attributes, CustomRequest};
use std::{
    collections::BTreeMap,
    sync::{Arc, Mutex, MutexGuard, PoisonError},
    time::Duration,
};
use time::OffsetDateTime;
use tokio::sync::watch;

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
    /// How long the queue hides a message from other readers. The reader renews it
    /// while it works, so a message whose process ended comes back soon.
    pub hidden: Duration,
}

impl Default for Times {
    fn default() -> Self {
        Self {
            patience: Duration::from_secs(10),
            deadline: Duration::from_secs(5 * 60),
            pause: Duration::from_millis(500),
            hidden: Duration::from_secs(30),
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
    pub(crate) opening: Gate,
    /// Held while the files of a bucket deployment are in memory.
    pub(crate) copying: Gate,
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
        self.stop.send_replace(true);
    }
}
