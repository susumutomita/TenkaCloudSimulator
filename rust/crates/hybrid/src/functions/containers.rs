//! Runs the images of functions whose stand-ins are in the emulator. The emulator
//! keeps the functions, their permissions and their invocations. A stand-in passes its
//! event on and returns the answer.
pub(super) use super::engine::Limited;
use super::{
    crew::Crew,
    engine::{Agent, Copied},
    environment::Environment,
    events::{Call, SLOTS},
    hosted::{Hosted, Invocation, StandIn},
    pool::{Phase, Pool, Room, Want},
};
use crate::{
    clock::Ctx,
    emulator::Emulator,
    forward::Forwarding,
    grants::Grants,
    ports::{Image, Images, Principal},
    provision::{ImageFunction, ImagePin},
    start::Start,
};
use anyhow::{Context, Result, anyhow, ensure};
use std::{
    collections::HashMap,
    path::PathBuf,
    sync::{Arc, Mutex, MutexGuard, OnceLock, PoisonError, Weak},
    time::Duration,
};
use tenka_sim_workload::{engine::Engine, front::Front};
use tokio::{
    sync::{Semaphore, watch},
    time::Instant,
};

/// With the copy of a large image.
const START: Duration = Duration::from_secs(300);
/// How long the engine keeps an image that no function runs.
const UNUSED: Duration = Duration::from_secs(3600);

pub(super) struct Parts {
    pub engine: Engine,
    pub path: PathBuf,
    pub network: String,
    pub agent: Agent,
    /// Of the engine.
    pub architecture: String,
    pub nowhere: Vec<String>,
    pub images: Arc<dyn Images>,
}

#[derive(Default)]
pub(super) struct State {
    pub(super) pool: Pool<Environment>,
    pub(super) calls: HashMap<String, Arc<Call>>,
    /// What the code of a function says, by the ARN of the function and with the key
    /// of its version.
    pub(super) stand_ins: HashMap<String, (String, StandIn)>,
    resolved: HashMap<String, (String, Arc<dyn Image>)>,
    /// By digest.
    pub copies: HashMap<String, Copied>,
}

/// What an event got.
pub(super) enum Taken {
    Ready(Arc<Environment>),
    Failed(Arc<Environment>),
    Late,
}

pub struct Containers {
    pub(super) me: Weak<Self>,
    pub(super) parts: Parts,
    pub(super) engine: Engine,
    pub(super) network: String,
    pub(super) architecture: String,
    /// Where the agent's image has its programs.
    pub(super) tools: String,
    /// The ports of the Runtime API and of the services by their names in AWS.
    pub(super) ports: (u16, u16),
    pub(super) emulator: Arc<Emulator>,
    pub(super) grants: Arc<Grants>,
    front: OnceLock<(Front, Arc<Forwarding>)>,
    pub(super) ctx: Ctx,
    stop: watch::Sender<bool>,
    pub(super) crew: Crew,
    pub(super) slots: Arc<Semaphore>,
    /// Keeps the copy and the removal of one image apart.
    pub(super) copying: Mutex<()>,
    state: Mutex<State>,
    /// An environment changed its state.
    change: watch::Sender<()>,
}

impl Containers {
    pub(super) fn new(start: &Start, parts: Parts) -> Arc<Self> {
        let (stop, stopped) = watch::channel(false);
        let real = (9001, 443);
        Arc::new_cyclic(|me| Self {
            me: me.clone(),
            engine: parts.engine.clone(),
            network: parts.network.clone(),
            architecture: parts.architecture.clone(),
            parts,
            tools: "/usr/bin/".into(),
            ports: real,
            emulator: start.emulator.clone(),
            grants: start.grants.clone(),
            front: OnceLock::new(),
            ctx: Ctx::until_stopped(start.stop.clone()).stopped_by(stopped),
            stop,
            crew: Crew::default(),
            slots: Arc::new(Semaphore::new(SLOTS)),
            copying: Mutex::default(),
            state: Mutex::default(),
            change: watch::Sender::new(()),
        })
    }

    /// Names the endpoint that the containers use and its CA, as for builds, and who
    /// answers the requests of roles there.
    pub fn attach(&self, address: &str, ca: &str, forwarding: Arc<Forwarding>) -> Result<()> {
        let front = Front::new(address, ca).map_err(|reason| anyhow!(reason))?;
        ensure!(
            self.front.set((front, forwarding)).is_ok(),
            "attached twice"
        );
        if let Some(me) = self.me.upgrade() {
            self.crew.start("function-containers", move || {
                while me.ctx.pause(Duration::from_secs(60)).is_ok() {
                    me.sweep(Instant::now());
                }
            });
        }
        Ok(())
    }

    /// Ends every container and removes the copies of the images.
    pub fn close(&self) {
        self.stop.send_replace(true);
        let mut state = self.state();
        let all: Vec<_> = state.pool.seats.iter().map(|seat| seat.id).collect();
        for id in all {
            self.retire(&mut state, id);
        }
        drop(state);
        self.crew.wait();
        let copies = std::mem::take(&mut self.state().copies);
        for copied in copies.values() {
            self.remove(copied);
        }
    }

    pub(super) fn state(&self) -> MutexGuard<'_, State> {
        self.state.lock().unwrap_or_else(PoisonError::into_inner)
    }

    pub(super) fn changed(&self) {
        self.change.send_replace(());
    }

    pub(super) fn endpoint(&self) -> Result<(Front, Arc<Forwarding>)> {
        let front = self.front.get().cloned();
        front.context("the simulator has no endpoint yet")
    }

    /// The hosts that a container must not find in its network. Without one, a request
    /// with synthetic credentials could reach the real host.
    pub(super) fn nowhere(&self) -> &[String] {
        if self.network == "none" {
            &[]
        } else {
            &self.parts.nowhere
        }
    }

    /// Waits for asynchronous work. Nothing if the time is over before it ends.
    pub(super) fn wait<T>(&self, ctx: &Ctx, work: impl Future<Output = T>) -> Option<T> {
        self.emulator.runtime().block_on(async {
            tokio::select! {
                biased;
                value = work => Some(value),
                _ = ctx.end() => None,
            }
        })
    }

    /// Returns an environment for one event, or the one that could not start.
    pub(super) fn take(
        &self,
        ctx: &Ctx,
        function: &Arc<Hosted>,
        caller: &Principal,
        event: &Arc<Invocation>,
    ) -> Taken {
        let want = Want {
            arn: &function.arn,
            key: &function.key,
            read: function.read,
        };
        let mut awaited: Option<(u64, Arc<Environment>)> = None;
        let mut change = self.change.subscribe();
        let taken = loop {
            if ctx.ended() {
                break Taken::Late;
            }
            change.borrow_and_update();
            let mut state = self.state();
            if let Some((_, own)) = &awaited
                && own.fault.get().is_some()
            {
                break Taken::Failed(own.clone());
            }
            let waits = awaited.as_ref().map(|(id, _)| *id);
            let (free, old) = state.pool.take(want, waits, Instant::now());
            for id in old {
                self.retire(&mut state, id);
            }
            if let Some(seat) = free.and_then(|id| state.pool.seat(id)) {
                break Taken::Ready(seat.own.clone());
            }
            if let Some(id) = waits
                && !state.pool.starts(id)
            {
                leave(&mut state, id); // It ended before this event had it.
                awaited = None;
            }
            if awaited.is_none() {
                let mut next = state.pool.abandoned(&function.key);
                if next.is_none() {
                    match state.pool.room(&function.arn) {
                        Room::Free => {
                            next = Some(self.add(&mut state, want, function, caller, event))
                        }
                        Room::After(id) => self.retire(&mut state, id),
                        Room::Full => {}
                    }
                }
                if let Some(seat) = next.and_then(|id| state.pool.seat(id)) {
                    seat.waiters += 1;
                    awaited = Some((seat.id, seat.own.clone()));
                }
            }
            drop(state);
            let _ = self.wait(ctx, change.changed());
        };
        if let Some((id, _)) = awaited {
            leave(&mut self.state(), id);
            self.changed(); // Others may use it now.
        }
        taken
    }

    fn add(
        &self,
        state: &mut State,
        want: Want<'_>,
        function: &Arc<Hosted>,
        caller: &Principal,
        event: &Arc<Invocation>,
    ) -> u64 {
        let own = Arc::new(Environment::new(function.clone(), caller, event.clone()));
        let id = state.pool.add(own.clone(), want, Instant::now());
        let me = self.me.upgrade();
        self.crew.start("function-start", move || {
            let Some(me) = me else { return };
            let fault = own.start(&me, &me.ctx.within(START)).err();
            let mut state = me.state();
            let failed = fault.is_some();
            if let Some(fault) = fault {
                let _ = own.fault.set(fault);
            }
            if let Some(seat) = state.pool.seat(id)
                && seat.phase == Phase::Starting
            {
                (seat.phase, seat.used) = (Phase::Waiting, Instant::now());
                if failed {
                    me.retire(&mut state, id);
                }
            }
            drop(state);
            own.started.send_replace(true);
            me.changed();
        });
        id
    }

    /// Ends an environment.
    pub(super) fn retire(&self, state: &mut State, id: u64) {
        let Some(seat) = state.pool.seat(id) else {
            return;
        };
        if seat.phase == Phase::Closing {
            return;
        }
        seat.phase = Phase::Closing;
        let (own, me) = (seat.own.clone(), self.me.upgrade());
        self.crew.start("function-end", move || {
            let Some(me) = me else { return };
            let mut started = own.started.subscribe();
            let started = started.wait_for(|started| *started);
            let _ = me
                .emulator
                .runtime()
                .block_on(async { started.await.is_ok() });
            own.close(&me);
            me.state().pool.remove(id);
            me.changed();
        });
    }

    /// Ends what nobody used for some time.
    pub(super) fn sweep(&self, now: Instant) {
        let mut state = self.state();
        for id in state.pool.unused(now) {
            self.retire(&mut state, id);
        }
        let State { pool, copies, .. } = &mut *state;
        for seat in &pool.seats {
            if let Some(copied) = copies.get_mut(&seat.digest) {
                copied.used = now;
            }
        }
        let unused = copies.extract_if(|_, copied| now.duration_since(copied.used) > UNUSED);
        let unused: Vec<_> = unused.map(|(_, copied)| copied).collect();
        drop(state);
        for copied in &unused {
            self.remove(copied);
        }
    }

    /// Notes which image an environment uses.
    pub(super) fn holds(&self, own: &Environment, digest: &str) {
        let mut state = self.state();
        let mut seats = state.pool.seats.iter_mut();
        if let Some(seat) = seats.find(|seat| std::ptr::eq(&*seat.own, own)) {
            seat.digest = digest.into();
        }
    }

    /// Returns the image of a function once the engine has a copy. The stand-in names
    /// the image by a digest. If it cannot, a tag is looked up once for each update of
    /// the function.
    pub(super) fn image(&self, ctx: &Ctx, function: &Hosted) -> Result<Arc<dyn Image>> {
        let known = self.state().resolved.get(&function.arn).cloned();
        let image = match known.filter(|(key, _)| *key == function.key) {
            Some((_, image)) => image,
            None => {
                let account = &function.about.account;
                let found = self.find(ctx, &function.image, account, &function.architecture);
                let image = found.map_err(|reason| {
                    anyhow!(
                        "cannot use the container image {}: {reason}",
                        function.image
                    )
                })?;
                let entry = (function.key.clone(), image.clone());
                self.state().resolved.insert(function.arn.clone(), entry);
                image
            }
        };
        let mut copied = self.copy(&image);
        let done = self.wait(ctx, copied.wait_for(Option::is_some));
        match done.and_then(Result::ok).and_then(|done| done.clone()) {
            Some(Ok(())) => Ok(image),
            Some(Err(reason)) => Err(anyhow!(
                "cannot copy the container image {}: {reason}",
                function.image
            )),
            None => Err(anyhow!(
                "the copy of the container image {} takes too long",
                function.image
            )),
        }
    }

    /// Pins the image of a function for its stand-in. The request still fails early if
    /// an image is missing, as it does in AWS.
    pub(super) fn prepare(
        &self,
        ctx: &Ctx,
        account: &str,
        function: &mut ImageFunction,
    ) -> Result<()> {
        if function.uri.is_empty() || function.architecture.is_empty() {
            return Ok(());
        }
        let find = |name: &str| self.find(ctx, name, account, &function.architecture);
        let pinned = function.pin.name == function.uri;
        let name = if pinned {
            &function.pin.image
        } else {
            &function.uri
        };
        let mut found = find(name);
        if found.is_err() && *name != function.uri {
            // The registry lost it, or the function has another architecture now.
            found = find(&function.uri);
        }
        match found {
            Ok(image) => {
                if function.certain {
                    self.copy(&image);
                }
                function.pin = ImagePin {
                    name: function.uri.clone(),
                    image: image.pinned().into(),
                };
                Ok(())
            }
            Err(reason) if function.certain => Err(anyhow!(
                "the source image {} is not usable: {reason}",
                function.uri
            )),
            Err(_) => Ok(()),
        }
    }

    pub(super) fn find(
        &self,
        ctx: &Ctx,
        uri: &str,
        account: &str,
        architecture: &str,
    ) -> Result<Arc<dyn Image>> {
        self.parts.images.find(ctx, uri, account, architecture)
    }
}

fn leave(state: &mut State, id: u64) {
    if let Some(seat) = state.pool.seat(id) {
        seat.waiters -= 1;
    }
}
