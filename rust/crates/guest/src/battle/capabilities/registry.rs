//! Provider-owned launch receipts. Identity is the retained allocation, never
//! a claim supplied in HTTP metadata. Stopped generations are not reusable.
mod origin;
mod registration;
#[cfg(test)]
mod tests;

use super::{Deployment, Error, Receipt, check_command};
use crate::{
    net::sessions::ProbeNic,
    probe::{
        command::{CommandClock, Dispatcher},
        scope::{Binding, Scope, Service},
        wire,
    },
    probeclock::Clock,
    qga::Context,
};
use std::{
    collections::BTreeMap,
    sync::{Arc, Mutex},
    time::Duration,
};
use tokio::time::Instant;
const LIMIT: usize = 1024;

#[derive(Clone)]
pub struct Launch {
    pub stack: String,
    pub instance: String,
    pub lease: String,
    pub scope: Scope,
    pub binding: Binding,
    pub services: Vec<Service>,
    pub nic: ProbeNic,
}
/// A trusted EC2 provider must return the same immutable launch descriptor
/// for its lifetime. Cleanup shares one deadline and honors cancellation.
pub trait Source: Send + Sync + 'static {
    fn launch(&self) -> anyhow::Result<Launch>;
    fn ready(&self) -> bool;
    fn seal(&self, ctx: &Context) -> impl Future<Output = bool> + Send;
    fn wait_cleanup(&self, ctx: &Context) -> impl Future<Output = bool> + Send;
}
struct Entry<S> {
    source: Arc<S>,
    scope: Scope,
    receipt: Receipt,
    sealed: bool,
}
struct State<S> {
    providers: BTreeMap<(String, String), Arc<S>>,
    entries: BTreeMap<String, Entry<S>>,
    handles: BTreeMap<String, String>,
}
type Verifier<S> = dyn Fn(&Context, &S) -> bool + Send + Sync;
pub struct Registry<S> {
    origin: String,
    clock: CommandClock,
    monotonic: Option<Clock>,
    entropy: Box<dyn Fn() -> anyhow::Result<[u8; 32]> + Send + Sync>,
    now: Box<dyn Fn() -> i64 + Send + Sync>,
    verify: Option<Box<Verifier<S>>>,
    state: Mutex<State<S>>,
}
const UNAVAILABLE: Error = Error(409, "Battle association unavailable");
const MISSING: Error = Error(409, "Battle receipt not registered");
const UNKNOWN: Error = Error(409, "Unknown Battle receipt");
const OUTCOME: Error = Error(409, "Battle command outcome unavailable");

impl<S: Source> Registry<S> {
    /// Supply fresh host randomness for every receipt, independently of
    /// the request, deployment key and operator-provided clock domain.
    pub fn new(
        origin: &str,
        clock: CommandClock,
        monotonic: Option<Clock>,
        now: impl Fn() -> i64 + Send + Sync + 'static,
        entropy: impl Fn() -> anyhow::Result<[u8; 32]> + Send + Sync + 'static,
    ) -> anyhow::Result<Self> {
        let valid = origin.split_once("://").is_some_and(|(scheme, host)| {
            let host = host.strip_suffix('#').unwrap_or(host);
            let host = host.strip_suffix('?').unwrap_or(host);
            matches!(scheme.to_ascii_lowercase().as_str(), "http" | "https")
                && !host.contains(['@', '/', '?', '#'])
                && origin::valid_host(host)
        });
        anyhow::ensure!(
            valid
                && !clock.domain.is_empty()
                && clock.valid_from_ms > 0
                && clock.valid_until_ms > clock.valid_from_ms,
            "invalid Battle provider configuration"
        );
        Ok(Self {
            origin: origin.into(),
            clock,
            monotonic,
            entropy: Box::new(entropy),
            now: Box::new(now),
            verify: None,
            state: Mutex::new(State {
                providers: BTreeMap::new(),
                entries: BTreeMap::new(),
                handles: BTreeMap::new(),
            }),
        })
    }
    pub fn with_driver(
        mut self,
        verify: impl Fn(&Context, &S) -> bool + Send + Sync + 'static,
    ) -> Self {
        self.verify = Some(Box::new(verify));
        self
    }
    pub fn configured(&self) -> bool {
        self.verify.is_some()
    }
    pub fn clock_domain(&self) -> &str {
        &self.clock.domain
    }
    pub fn monotonic(&self) -> Option<&Clock> {
        self.monotonic.as_ref()
    }
    fn dispatcher<'a>(
        &'a self,
        scope: &'a Scope,
        name: &str,
    ) -> crate::probe::Result<Dispatcher<'a>> {
        match &self.monotonic {
            Some(c) => Dispatcher::new_v2(scope, name, c),
            None => Dispatcher::new(scope, name, self.clock.clone(), &self.now),
        }
    }

    fn associate(&self, ctx: &Context, owner: &Deployment, resolve: bool) -> Result<String, Error> {
        if !owner.valid() {
            return Err(Error(400, "Invalid Battle correlation"));
        }
        let key = owner.key();
        let (prior, supplied) = {
            let state = self.state.lock().map_err(|_| UNAVAILABLE)?;
            (
                state.entries.get(&key).map(|e| e.source.clone()),
                state
                    .providers
                    .get(&(owner.stack_id.clone(), owner.instance_id.clone()))
                    .cloned(),
            )
        };
        if resolve
            && let Some(verify) = &self.verify
            && !supplied.as_ref().is_some_and(|s| {
                prior.as_ref().is_none_or(|old| Arc::ptr_eq(old, s)) && verify(ctx, s)
            })
        {
            return Err(Error(409, "Battle canonical deployment is not ready"));
        }
        if prior.is_none()
            && let Some(source) = supplied
        {
            self.register(
                owner,
                source,
                &BTreeMap::from([
                    ("frontend".into(), "frontend".into()),
                    ("api".into(), "api".into()),
                ]),
            )
            .map_err(|_| UNAVAILABLE)?;
        }
        Ok(key)
    }
    pub fn resolve(&self, ctx: &Context, owner: &Deployment) -> Result<Receipt, Error> {
        let key = self.associate(ctx, owner, true)?;
        let state = self.state.lock().map_err(|_| UNAVAILABLE)?;
        let entry = state
            .entries
            .get(&key)
            .filter(|e| e.receipt.binding.owner == *owner)
            .ok_or(MISSING)?;
        if entry.sealed || !entry.source.ready() {
            return Err(Error(409, "Battle receipt not ready"));
        }
        Ok(entry.receipt.clone())
    }
    pub async fn seal(&self, ctx: &Context, owner: &Deployment) -> Result<(bool, bool), Error> {
        let key = self.associate(ctx, owner, false)?;
        let source = {
            let mut state = self.state.lock().map_err(|_| UNAVAILABLE)?;
            let entry = state
                .entries
                .get_mut(&key)
                .filter(|e| e.receipt.binding.owner == *owner)
                .ok_or(MISSING)?;
            entry.sealed = true;
            entry.source.clone()
        };
        let drain = ctx.child(Instant::now() + Duration::from_secs(8));
        let sealed = source.seal(&drain).await;
        let joined = source.wait_cleanup(&drain).await;
        drain.cancel();
        Ok((sealed, sealed && joined))
    }
    pub fn dispatch(
        &self,
        handle: &str,
        slot: &str,
        action: &str,
        raw: &[u8],
    ) -> Result<Option<wire::Snapshot>, Error> {
        let (scope, name, blocked) = {
            let state = self.state.lock().map_err(|_| UNAVAILABLE)?;
            let entry = state
                .handles
                .get(handle)
                .and_then(|k| state.entries.get(k))
                .ok_or(UNKNOWN)?;
            let mapping = entry.receipt.slots.get(slot).ok_or(UNKNOWN)?;
            (
                entry.scope.clone(),
                mapping.service.name.clone(),
                entry.sealed || !entry.source.ready(),
            )
        };
        check_command(action, raw, true, blocked)?;
        self.dispatcher(&scope, &name)
            .and_then(|d| d.dispatch(raw))
            .map_err(|_| OUTCOME)
    }
}
