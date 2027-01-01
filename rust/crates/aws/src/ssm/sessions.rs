//! Interactive sessions on the instances that run. The store owns the shell
//! between two connections of its user, and asks the role of that user again
//! before every use. It never gives its channel to the guest away.
pub mod native;
#[cfg(test)]
mod tests;

use super::{
    channel::Stream,
    state::{self, Event, Reservation},
};
use crate::sdk::{Session, digest_text};
use anyhow::{anyhow, bail, ensure};
use rusqlite::Connection;
use std::{
    collections::BTreeMap,
    sync::{Arc, Mutex},
    time::Duration,
};
use tenka_sim_core::{
    Host,
    id::random_hex,
    policy::{Decision, PolicyContext},
};
use tenka_sim_guest::{
    battle::instance::sessions::{Backend, Provider, Target},
    qga::Context,
    session::Driver,
};
use tenka_sim_rules::{
    parameters::Failure,
    ssm::session::{self as rules, Permission, Phase, Turn, Use},
};
use tokio::{
    sync::{Mutex as Gate, RwLock, RwLockReadGuard},
    time::Instant,
};

/// How long the end of a session waits for the guest, and then for this side.
const EXIT: Duration = Duration::from_secs(5);

type Database = Arc<Mutex<Connection>>;
type Clock = Arc<dyn Host + Send + Sync>;

#[derive(Debug)]
pub enum Error {
    /// Somebody uses the only shell of the instance.
    Busy,
    Refused(Failure),
    /// For the operator. The participant learns only that it did not work.
    Internal(anyhow::Error),
}
pub type Result<T> = std::result::Result<T, Error>;
impl<E: Into<anyhow::Error>> From<E> for Error {
    fn from(e: E) -> Self {
        Self::Internal(e.into())
    }
}
impl Error {
    pub fn failure(self) -> Failure {
        match self {
            Self::Busy => rules::busy(),
            Self::Refused(failure) => failure,
            Self::Internal(_) => Failure::internal(),
        }
    }
}

/// Who asks. A terminal of the console is bound to one instance.
#[derive(Clone)]
pub struct Caller {
    pub session: Session,
    pub bound: Option<(String, String)>,
}
impl Caller {
    fn within(&self, region: &str, instance: &str) -> Result<()> {
        let inside = self
            .bound
            .as_ref()
            .is_none_or(|(r, i)| r == region && i == instance);
        if inside {
            return Ok(());
        }
        Err(Error::Internal(anyhow!(
            "terminal target boundary mismatch"
        )))
    }
}

/// What opens the data channel of a session, once.
pub struct Ticket {
    pub session: String,
    pub token: String,
}

struct State {
    phase: Phase,
    driver: Option<Arc<Driver>>,
    token: Option<(String, Instant)>,
    /// A newer channel, a resume and the end of the session raise it.
    generation: u64,
    channel: Option<Context>,
    attached: bool,
    detached: Instant,
}
impl State {
    /// Ends the data channel and its token, not the shell.
    fn revoke(&mut self) {
        self.token = None;
        self.generation += 1;
        self.detach();
    }
    fn detach(&mut self) {
        if self.attached {
            (self.attached, self.detached) = (false, Instant::now());
        }
        if let Some(channel) = self.channel.take() {
            channel.cancel();
        }
    }
    fn active(&self) -> bool {
        self.driver.as_ref().is_some_and(|d| d.active())
    }
}

struct Live {
    id: String,
    target: Target,
    owner: Session,
    lifetime: Context,
    record: Mutex<Reservation>,
    /// Every use of the shell shares it. An end waits for all of them.
    gate: RwLock<()>,
    /// What the shell printed while its reader left.
    kept: Gate<Option<Vec<u8>>>,
    /// What a client of the AWS protocol and this side have agreed on.
    stream: Arc<Gate<Stream>>,
    state: Mutex<State>,
}
impl Live {
    fn phase(&self) -> Phase {
        self.state.lock().unwrap().phase
    }
    fn owned(&self, session: &Session) -> bool {
        self.owner.owner_ref() == session.owner_ref()
    }
    /// Makes room for a new session of `next`, unless this one is in use.
    fn give_way(&self, next: &Session) -> Turn {
        let mut state = self.state.lock().unwrap();
        let turn = rules::turn(&Use {
            phase: state.phase,
            active: state.active(),
            attached: state.attached,
            detached_ms: state
                .detached
                .elapsed()
                .as_millis()
                .try_into()
                .unwrap_or(u64::MAX),
            same_owner: self.owned(next),
        });
        if turn == Turn::Close {
            state.phase = Phase::Closing;
            state.revoke();
        }
        turn
    }
}

#[derive(Default)]
struct Entries {
    closed: bool,
    live: BTreeMap<String, Arc<Live>>,
}

pub struct Sessions<P: Provider> {
    db: Database,
    host: Clock,
    backend: Arc<Backend<P>>,
    lifetime: Context,
    entries: Mutex<Entries>,
}

impl<P: Provider> Sessions<P> {
    /// The channels of an earlier process ended with it.
    pub fn new(
        db: Database,
        host: Clock,
        backend: Arc<Backend<P>>,
        lifetime: Context,
    ) -> anyhow::Result<Self> {
        let initialized = state::initialize(&mut *db.lock().map_err(|_| unusable())?);
        initialized.map_err(stored)?;
        Ok(Self {
            db,
            host,
            backend,
            lifetime,
            entries: Mutex::default(),
        })
    }

    /// Whether the shell of an instance could be opened now. Nothing starts.
    pub async fn connectable(&self, ctx: &Context, region: &str, instance: &str) -> bool {
        self.resolve(ctx, region, instance).await.is_ok()
    }
    async fn resolve(&self, ctx: &Context, region: &str, instance: &str) -> Result<Target> {
        let (backend, ctx) = (self.backend.clone(), ctx.clone());
        let (region, instance) = (region.to_owned(), instance.to_owned());
        let target =
            tokio::task::spawn_blocking(move || backend.resolve(&ctx, &region, &instance)).await?;
        target.map_err(|_| Error::Refused(rules::unavailable()))
    }

    /// Asks the current policy of the role for all of it at once. Separate
    /// answers could come from different policies.
    async fn allowed(&self, session: &Session, wanted: Vec<Permission>, tag: &str) -> Result<()> {
        let mut values = PolicyContext::from([("aws:userid".into(), session.user_id().into())]);
        if !tag.is_empty() {
            let key = "ssm:resourceTag/aws:ssmmessages:session-id";
            values.insert(key.into(), tag.into());
        }
        let (db, host, session) = (self.db.clone(), self.host.clone(), session.clone());
        let allowed = tokio::task::spawn_blocking(move || {
            let snapshot = session.snapshot(&*db.lock().map_err(|_| unusable())?);
            let snapshot = snapshot.ok_or_else(|| anyhow!("the role has changed"))?;
            ensure!(
                session.expires() > host.unix_millis(),
                "the role session has expired"
            );
            Ok::<_, anyhow::Error>(wanted.iter().all(|(action, resource)| {
                snapshot.decision_known(action, resource, &values, &[]) == Decision::Allowed
            }))
        })
        .await??;
        if allowed {
            Ok(())
        } else {
            Err(Error::Refused(rules::refused()))
        }
    }
    /// For the owner of the session, whose own sessions carry their name.
    async fn allowed_on(&self, live: &Live, action: &'static str) -> Result<()> {
        let wanted = rules::on(action, &live.target.region, &live.id);
        self.allowed(&live.owner, vec![wanted], live.owner.user_id())
            .await
    }

    pub async fn start(
        &self,
        ctx: &Context,
        caller: &Caller,
        region: &str,
        instance: &str,
        document: &str,
    ) -> Result<Ticket> {
        caller.within(region, instance)?;
        rules::document(document).map_err(Error::Refused)?;
        let wanted = rules::start(region, instance).to_vec();
        self.allowed(&caller.session, wanted.clone(), "").await?;
        let target = self.resolve(ctx, region, instance).await?;
        let record = Reservation::new(
            &*self.host,
            &caller.session,
            state::Target {
                region: target.region.clone(),
                stack_id: target.stack_id.clone(),
                instance_id: target.instance_id.clone(),
            },
        )
        .map_err(stored)?;
        // Without a limit of its own, a session lasts as long as the sign-in.
        let left = record.deadline_ms().saturating_sub(self.host.unix_millis());
        let left = Duration::from_millis(left.try_into().unwrap_or_default());
        let live = Arc::new(Live {
            id: record.id().to_owned(),
            target,
            owner: caller.session.clone(),
            lifetime: self.lifetime.child(Instant::now() + left),
            record: Mutex::new(record),
            gate: RwLock::default(),
            kept: Gate::default(),
            stream: Arc::default(),
            state: Mutex::new(State {
                phase: Phase::Starting,
                driver: None,
                token: None,
                generation: 0,
                channel: None,
                attached: false,
                detached: Instant::now(),
            }),
        });
        self.admit(&live).await?;
        if let Err(e) = self.record(&live, |record, db| record.reserve(db)).await {
            live.lifetime.cancel();
            self.entries.lock().unwrap().live.remove(&live.id);
            return Err(e);
        }
        let started = self.open(ctx, &live, wanted).await;
        if started.is_err() {
            // What is left of it must not keep the instance busy. An end that
            // is not complete now is tried again by the next start.
            {
                let mut state = live.state.lock().unwrap();
                if state.phase != Phase::Shutdown {
                    state.phase = Phase::Closing;
                }
                state.revoke();
            }
            let _ = self.end(&live).await;
        }
        started
    }

    async fn open(&self, ctx: &Context, live: &Live, wanted: Vec<Permission>) -> Result<Ticket> {
        let driver = self.backend.open(&live.lifetime, &live.target).await?;
        live.state.lock().unwrap().driver = Some(driver.clone());
        let mut id = [0; 16];
        self.host.random(&mut id).map_err(anyhow::Error::msg)?;
        driver.open(ctx, id, 24, 80).await?;
        self.allowed(&live.owner, wanted, "").await?;
        need(driver.active(), "the shell ended while it started")?;
        self.record(live, |record, db| {
            record.transition(db, Event::ChannelReady)
        })
        .await?;
        let entries = self.entries.lock().unwrap();
        need(!entries.closed, "the simulator ends")?;
        let mut state = live.state.lock().unwrap();
        need(state.phase == Phase::Starting, "the session was closed")?;
        state.phase = Phase::Connected;
        self.ticket(live, &mut state)
    }

    fn ticket(&self, live: &Live, state: &mut State) -> Result<Ticket> {
        let token = random_hex::<32>(&*self.host).map_err(anyhow::Error::msg)?;
        let until = Instant::now() + Duration::from_millis(rules::TOKEN_MS);
        state.token = Some((digest_text(token.as_bytes()), until));
        (state.attached, state.detached) = (false, Instant::now());
        Ok(Ticket {
            session: live.id.clone(),
            token,
        })
    }

    /// The database may wait for its lock.
    async fn record(
        &self,
        live: &Live,
        change: impl FnOnce(&mut Reservation, &mut Connection) -> std::result::Result<(), state::Error>,
    ) -> Result<()> {
        let change = || {
            let mut db = self.db.lock().map_err(|_| unusable())?;
            change(&mut live.record.lock().unwrap(), &mut db).map_err(stored)
        };
        Ok(change()?)
    }

    async fn admit(&self, live: &Arc<Live>) -> Result<()> {
        loop {
            let earlier = {
                let mut entries = self.entries.lock().unwrap();
                need(!entries.closed, "the simulator ends")?;
                forget_oldest(&mut entries.live);
                let full = entries.live.len() >= rules::QUOTA;
                let earlier = entries.live.values().find(|other| {
                    let state = other.state.lock().unwrap();
                    other.target == live.target && !state.phase.over()
                        || full && state.phase == Phase::Connected && !state.active()
                });
                let Some(earlier) = earlier.cloned() else {
                    need(!full, "local session quota reached")?;
                    entries.live.insert(live.id.clone(), live.clone());
                    return Ok(());
                };
                earlier
            };
            if earlier.give_way(&live.owner) == Turn::Busy {
                return Err(Error::Busy);
            }
            self.end(&earlier).await?;
        }
    }

    fn find(&self, caller: &Caller, region: Option<&str>, id: &str) -> Result<Arc<Live>> {
        let live = self.entries.lock().unwrap().live.get(id).cloned();
        let live = live
            .filter(|l| region.is_none_or(|r| r == l.target.region) && l.owned(&caller.session))
            .ok_or_else(|| Error::Refused(rules::foreign()))?;
        caller.within(&live.target.region, &live.target.instance_id)?;
        Ok(live)
    }

    /// Gives a new token to the owner, whose earlier connection ends.
    pub async fn resume(&self, caller: &Caller, region: &str, id: &str) -> Result<Ticket> {
        const ACTION: &str = "ssm:ResumeSession";
        let live = self.find(caller, Some(region), id)?;
        self.allowed_on(&live, ACTION).await?;
        {
            let mut state = live.state.lock().unwrap();
            need(state.phase == Phase::Connected, "session cannot be resumed")?;
            state.phase = Phase::Resuming;
            state.revoke();
        }
        let _gate = live.gate.write().await;
        let allowed = self.allowed_on(&live, ACTION).await;
        let mut state = live.state.lock().unwrap();
        need(state.phase == Phase::Resuming, "the session was closed")?;
        state.phase = Phase::Connected;
        need(state.active(), "session cannot be resumed")?;
        allowed?;
        self.ticket(&live, &mut state)
    }

    pub async fn terminate(
        &self,
        ctx: &Context,
        caller: &Caller,
        region: &str,
        id: &str,
    ) -> Result<()> {
        let live = self.find(caller, Some(region), id)?;
        self.allowed_on(&live, "ssm:TerminateSession").await?;
        {
            let mut state = live.state.lock().unwrap();
            need(
                matches!(state.phase, Phase::Connected | Phase::Closing),
                "session is not connected",
            )?;
            state.phase = Phase::Closing;
            state.revoke();
        }
        Ok(self.finish(ctx, &live).await?)
    }

    /// An end without a request of its owner. The guest may not confirm it:
    /// its relay ends the shell when the channel closes, and the next channel
    /// opens only to a relay that started again.
    async fn end(&self, live: &Live) -> Result<()> {
        let ended = self.finish(&Context::default(), live).await;
        if live.phase().over() {
            return Ok(());
        }
        Ok(ended?)
    }

    /// Ends the shell, closes the channel and records the outcome. The error
    /// is an end that the guest did not confirm, or a channel that is still
    /// open. Only the latter keeps the session.
    async fn finish(&self, ctx: &Context, live: &Live) -> anyhow::Result<()> {
        let _gate = live.gate.write().await;
        let (phase, driver) = {
            let state = live.state.lock().unwrap();
            (state.phase, state.driver.clone())
        };
        match phase {
            Phase::Terminated => return Ok(()),
            Phase::Failed => bail!("the guest did not confirm the end of the session"),
            _ => {}
        }
        let mut exit = Err(anyhow!("the session has no shell"));
        if let Some(driver) = &driver {
            let ask = ctx.child(Instant::now() + EXIT);
            exit = driver.terminate(&ask).await.map_err(Into::into);
        }
        live.lifetime.cancel();
        if let Some(driver) = &driver {
            driver.revoke();
            let local = Context::until(Instant::now() + EXIT);
            driver.wait_cleanup(&local).await?;
        }
        let (event, phase) = match &exit {
            Ok(()) => (Event::ExitConfirmed, Phase::Terminated),
            Err(_) => (Event::ExitUnconfirmed, Phase::Failed),
        };
        let recorded = self
            .record(live, |record, db| record.transition(db, event))
            .await;
        if let Err(Error::Internal(e)) = recorded {
            return Err(e);
        }
        live.state.lock().unwrap().phase = phase;
        exit
    }

    /// The token opens one channel, and only for the role that started it.
    pub async fn channel(
        self: &Arc<Self>,
        caller: &Caller,
        id: &str,
        token: &str,
    ) -> Result<Channel<P>> {
        let live = self.find(caller, None, id)?;
        let digest = digest_text(token.as_bytes());
        let valid = |state: &State| {
            state.phase == Phase::Connected
                && state.token.as_ref().is_some_and(|(known, until)| {
                    Instant::now() < *until
                        && constant_time_eq::constant_time_eq(known.as_bytes(), digest.as_bytes())
                })
        };
        need(
            valid(&live.state.lock().unwrap()),
            "invalid session channel token",
        )?;
        self.allowed_on(&live, rules::OPEN_CHANNEL).await?;
        let (ctx, generation) = {
            let mut state = live.state.lock().unwrap();
            need(valid(&state), "invalid session channel token")?;
            need(state.active(), "the shell is not active")?;
            let ctx = live.lifetime.scoped();
            state.token = None;
            state.channel = Some(ctx.clone());
            state.attached = true;
            (ctx, state.generation)
        };
        Ok(Channel {
            sessions: self.clone(),
            live,
            generation,
            ctx,
        })
    }

    /// Ends every shell. The machines are stopped only after it.
    pub async fn shutdown(&self, ctx: &Context) -> anyhow::Result<()> {
        let entries: Vec<_> = {
            let mut entries = self.entries.lock().unwrap();
            entries.closed = true;
            let open = entries.live.values().filter(|l| !l.phase().over());
            open.cloned().collect()
        };
        for live in &entries {
            let mut state = live.state.lock().unwrap();
            state.phase = Phase::Shutdown;
            state.revoke();
        }
        let mut failures = Vec::new();
        for live in entries {
            // A shell that ended before leaves only this side to close.
            let active = live.state.lock().unwrap().active();
            let ended = tokio::select! {
                ended = self.finish(ctx, &live) => ended,
                _ = ctx.cancelled() => Err(anyhow!("its user did not leave it")),
            };
            live.lifetime.cancel();
            if let Err(e) = ended
                && (active || !live.phase().over())
            {
                failures.push(format!("session {}: {e:#}", live.id));
            }
        }
        if let Err(e) = self.backend.wait_cleanup(ctx).await {
            failures.push(format!("{e:#}"));
        }
        ensure!(failures.is_empty(), "{}", failures.join("\n"));
        Ok(())
    }
}

fn need(ok: bool, why: &'static str) -> Result<()> {
    if ok {
        return Ok(());
    }
    Err(Error::Internal(anyhow!(why)))
}
fn unusable() -> anyhow::Error {
    anyhow!("the database is not usable")
}
fn stored(e: state::Error) -> anyhow::Error {
    anyhow!("session record: {e:?}")
}

fn forget_oldest(live: &mut BTreeMap<String, Arc<Live>>) {
    if live.len() < rules::QUOTA {
        return;
    }
    let oldest = live
        .values()
        .filter(|l| l.phase().over())
        .min_by_key(|l| l.lifetime.deadline())
        .map(|l| l.id.clone());
    if let Some(id) = oldest {
        live.remove(&id);
    }
}

/// One connection of the user to the shell. Dropping it leaves the shell.
pub struct Channel<P: Provider> {
    sessions: Arc<Sessions<P>>,
    live: Arc<Live>,
    generation: u64,
    ctx: Context,
}
impl<P: Provider> Drop for Channel<P> {
    fn drop(&mut self) {
        self.ctx.cancel();
        let mut state = self.live.state.lock().unwrap();
        if state.generation == self.generation {
            state.detach();
        }
    }
}
impl<P: Provider> Channel<P> {
    /// It also ends with the session, and when a newer connection replaces it.
    pub fn context(&self) -> &Context {
        &self.ctx
    }
    /// Only one connection at a time uses it. The next one goes on with it.
    pub fn stream(&self) -> &Arc<Gate<Stream>> {
        &self.live.stream
    }
    async fn checked(&self) -> Result<(RwLockReadGuard<'_, ()>, Arc<Driver>)> {
        let gate = self.live.gate.read().await;
        self.ctx.check()?;
        let driver = {
            let state = self.live.state.lock().unwrap();
            let current = state.phase == Phase::Connected && state.generation == self.generation;
            state.driver.clone().filter(|_| current)
        };
        let driver = driver.ok_or_else(|| anyhow!("another connection has the session"))?;
        self.sessions
            .allowed_on(&self.live, rules::OPEN_CHANNEL)
            .await?;
        Ok((gate, driver))
    }
    pub async fn input(&self, data: &[u8]) -> Result<()> {
        let (_gate, driver) = self.checked().await?;
        Ok(driver.input(data).await?)
    }
    pub async fn resize(&self, rows: u16, cols: u16) -> Result<()> {
        let (_gate, driver) = self.checked().await?;
        Ok(driver.resize(rows, cols).await?)
    }
    /// What the shell printed, or nothing after its end. Output that comes
    /// while this connection ends is for the next one.
    pub async fn next(&self) -> Result<Option<Vec<u8>>> {
        let (_gate, driver) = self.checked().await?;
        let mut kept = self.live.kept.lock().await;
        if kept.is_none() {
            let printed = tokio::select! {
                biased;
                _ = self.ctx.cancelled() => bail_ended(&self.ctx)?,
                printed = driver.next(&self.live.lifetime) => printed?,
            };
            let Some(printed) = printed else {
                return Ok(None);
            };
            *kept = Some(printed);
        }
        self.ctx.check()?;
        self.sessions
            .allowed_on(&self.live, rules::OPEN_CHANNEL)
            .await?;
        Ok(kept.take())
    }
}
fn bail_ended<T>(ctx: &Context) -> Result<T> {
    ctx.check()?;
    Err(Error::Internal(anyhow!("the connection ended")))
}
