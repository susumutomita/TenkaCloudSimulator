//! The plugged-in network card of one machine. A reader and a writer move
//! frames between its cable and one TCP stack. Every frame passes the owner's
//! authority on its way. The end of either one is the end of the whole card.
mod exchange;
mod stream;
#[cfg(test)]
mod tests;
pub use exchange::Probe;
pub use stream::Stream;

use super::{
    Error, Result,
    attachment::{Descriptor, Persistent},
    observer::{self, check},
    operation::{Observation, Registry},
    outcome::Failure,
    owned::{Permit, Resource, Session},
    passive,
    scope::Scope,
    wire::Time,
};
use crate::{
    net::{
        arp, frame,
        routes::TcpDirection,
        sessions::{MAX_PROBE_SESSION_LIFETIME, ProbeError, TcpProbeSessions},
        tcp::{self, Stack},
    },
    qga::Context,
};
use std::{
    future::poll_fn,
    pin::Pin,
    sync::{Arc, Mutex, MutexGuard},
    task::ready,
    time::Duration,
};
use tokio::{
    runtime::Handle,
    sync::{Notify, watch},
    task::JoinSet,
    time::{Instant, sleep_until},
};

const CLOSE_TIMEOUT: Duration = Duration::from_secs(5);

/// Serves one connection of the guest to the passive service until it ends.
pub type Serve<R> =
    Box<dyn Fn(Stream<R>) -> Pin<Box<dyn Future<Output = ()> + Send>> + Send + Sync>;

pub struct Nic<R: Resource> {
    owner: Arc<Session<R>>,
    descriptor: Descriptor,
    tuples: TcpProbeSessions,
    lifetime: Context,
    start: Instant,
    stack: Mutex<Stack>,
    wake: Notify,
    ended: watch::Sender<Option<Result<()>>>,
}

fn first(failure: Failure) -> Error {
    failure.causes().first().copied().unwrap_or(Error::Closed)
}

impl<R: Resource> Nic<R> {
    /// Takes over the cable of the owner. The seed makes the sequence numbers
    /// of TCP unpredictable. Needs a runtime with timers.
    pub fn start(
        owner: Arc<Session<R>>,
        descriptor: &Descriptor,
        until: Instant,
        seed: u64,
        serve: Serve<R>,
    ) -> Result<Arc<Self>> {
        let runtime = Handle::try_current().map_err(|_| Error::OwnedSession)?;
        let now = Instant::now();
        let until = passive::deadline(Some(owner.lifetime()), Some(until), now)?;
        let nic = &descriptor.config.nic;
        let responder = descriptor
            .arp
            .map(arp::Responder::new)
            .transpose()
            .map_err(|_| Error::Config)?;
        let stack = Stack::new(
            nic.clone(),
            descriptor.passive,
            responder,
            Duration::ZERO,
            seed,
        )
        .map_err(|_| Error::Config)?;
        let lifetime = owner.lifetime().child(until);
        let tuples = TcpProbeSessions::new(&lifetime, nic.clone(), until).map_err(tuple_error)?;
        let card = Arc::new(Self {
            owner,
            descriptor: descriptor.clone(),
            tuples,
            lifetime,
            start: now,
            stack: Mutex::new(stack),
            wake: Notify::new(),
            ended: watch::channel(None).0,
        });
        // Authority is checked synchronously and may wait for a change of the
        // network, so neither direction may occupy a thread of the runtime.
        let (input, output) = (card.clone(), card.clone());
        let (a, b) = (runtime.clone(), runtime.clone());
        let reader = runtime.spawn_blocking(move || a.block_on(input.pump(input.receive())));
        let writer = runtime.spawn_blocking(move || b.block_on(output.pump(output.send())));
        let service = card.clone();
        runtime.spawn(async move {
            service.accept(serve).await;
            let results = [reader.await, writer.await].map(|r| r.unwrap_or(Err(Error::Closed)));
            service.tuples.revoke();
            let outcome = results.into_iter().find(Result::is_err).unwrap_or(Ok(()));
            service.ended.send_replace(Some(outcome));
        });
        Ok(card)
    }

    fn now(&self) -> Duration {
        Instant::now().saturating_duration_since(self.start)
    }
    fn stack(&self) -> MutexGuard<'_, Stack> {
        self.stack.lock().unwrap_or_else(|e| e.into_inner())
    }

    async fn pump(&self, work: impl Future<Output = Result<()>>) -> Result<()> {
        let result = tokio::select! {
            biased;
            _ = self.lifetime.cancelled() => Ok(()),
            result = work => result,
        };
        // A late error of a card that is already closed is its ordinary end.
        let result = if self.lifetime.is_cancelled() {
            Ok(())
        } else {
            result
        };
        if result.is_err() {
            self.owner.revoke();
        }
        self.lifetime.cancel();
        self.stack().shutdown();
        result
    }

    async fn receive(&self) -> Result<()> {
        let mut buffer = vec![0; 1 << 16];
        let mut held = Vec::new();
        loop {
            let n = self.owner.read(&mut buffer).await?;
            if n == 0 {
                return Err(Error::Closed);
            }
            held.extend_from_slice(&buffer[..n]);
            let mut rest = &held[..];
            while let Some(frame) = frame::split(&mut rest).map_err(|_| Error::Io)? {
                // What nobody here can use needs no authority either.
                if !self.stack().claims(frame) {
                    continue;
                }
                let received = self
                    .owner
                    .commit_frame(&self.lifetime, TcpDirection::FromPeer, frame, || {
                        self.stack().receive(self.now(), frame);
                        Ok(())
                    })
                    .await;
                match received {
                    Ok(()) => self.wake.notify_one(),
                    // Its connection ended meanwhile, and its authority too.
                    Err(_) if !self.stack().claims(frame) => {}
                    Err(e) => return Err(first(e)),
                }
            }
            let used = held.len() - rest.len();
            held.drain(..used);
        }
    }

    async fn send(&self) -> Result<()> {
        loop {
            let now = self.now();
            let (frame, again) = {
                let mut stack = self.stack();
                (stack.poll(now), stack.poll_at(now))
            };
            if let Some(frame) = frame {
                self.owner
                    .send(&self.lifetime, &frame)
                    .await
                    .map_err(first)?;
                continue;
            }
            let timer = async {
                match again {
                    Some(t) => sleep_until(self.start + t).await,
                    None => std::future::pending().await,
                }
            };
            tokio::select! {
                _ = self.wake.notified() => {}
                _ = timer => {}
            }
        }
    }

    async fn accept(self: &Arc<Self>, serve: Serve<R>) {
        let mut calls = JoinSet::new();
        while let Some(id) = poll_fn(|cx| self.stack().accept(cx.waker())).await {
            while calls.try_join_next().is_some() {}
            calls.spawn(serve(Stream::new(self.clone(), id)));
        }
        calls.shutdown().await;
    }

    fn open_probe(self: &Arc<Self>, ctx: &Context, port: u16) -> Result<Probe<R>> {
        check(&self.lifetime)?;
        let tuple = self.tuples.open(ctx, port).map_err(tuple_error)?;
        Ok(Probe::new(self.clone(), tuple))
    }
}

fn tuple_error(e: ProbeError) -> Error {
    match e {
        ProbeError::Capacity => Error::SessionCapacity,
        ProbeError::Deadline => Error::Deadline,
        ProbeError::Cancelled => Error::Cancelled,
        ProbeError::Session | ProbeError::Route(_) => Error::Config,
        _ => Error::Closed,
    }
}
fn stack_error(e: tcp::Error) -> Error {
    match e {
        tcp::Error::Config => Error::Config,
        tcp::Error::Budget => Error::Limit,
        tcp::Error::Expired => Error::Deadline,
        tcp::Error::Refused | tcp::Error::Reset => Error::Io,
        tcp::Error::Closed => Error::Closed,
    }
}

impl<R: Resource> Persistent for Nic<R> {
    type Probe = Probe<R>;
    fn lifetime(&self) -> &Context {
        &self.lifetime
    }
    fn bind(self: &Arc<Self>, d: &Descriptor) -> Result<Scope> {
        if d.binding != self.descriptor.binding || d.services != self.descriptor.services {
            return Err(Error::Binding);
        }
        let backend = Arc::new(observer::Persistent(self.clone()));
        Registry::new(d.config.nic.service_ports.clone(), backend).bind(d.binding, &d.services)
    }
    fn begin_close(&self) {
        self.lifetime.cancel();
    }
    /// Says that both directions have ended, not how. `wait` has the reason.
    async fn close(&self, ctx: &Context) -> Result<()> {
        self.begin_close();
        match self.wait(ctx).await {
            Err(e @ (Error::DrainPending | Error::DrainUncertain)) => Err(e),
            _ => Ok(()),
        }
    }
    async fn wait(&self, ctx: &Context) -> Result<()> {
        let mut ended = self.ended.subscribe();
        tokio::select! {
            biased;
            result = ended.wait_for(|v| v.is_some()) => match result {
                Ok(v) => v.unwrap_or(Ok(())),
                Err(_) => Err(Error::DrainUncertain),
            },
            _ = ctx.cancelled() => Err(Error::DrainPending),
        }
    }
    fn open(self: &Arc<Self>, ctx: &Context, port: u16) -> Result<Arc<Probe<R>>> {
        self.open_probe(ctx, port).map(Arc::new)
    }
}

/// The owner admits the connection while an observer or the connection itself
/// still holds this.
pub struct Admitted(Mutex<Option<Permit>>);
impl Drop for Admitted {
    fn drop(&mut self) {
        if let Some(closed) = self.0.get_mut().unwrap_or_else(|e| e.into_inner()).take() {
            closed();
        }
    }
}

impl<R: Resource> observer::Transport for Nic<R> {
    type Probe = Probe<R>;
    type Permit = Arc<Admitted>;
    #[expect(clippy::disallowed_methods, reason = "native pair of clocks")]
    fn now(&self) -> Time {
        Time {
            epoch: std::time::SystemTime::now(),
            monotonic: std::time::Instant::now(),
        }
    }
    fn allowed(&self, port: u16) -> bool {
        self.descriptor.config.nic.service_ports.contains(&port)
    }
    fn lifetime(&self) -> &Context {
        &self.lifetime
    }
    fn admission(&self) -> Result<()> {
        check(&self.lifetime)
    }
    async fn open(self: Arc<Self>, ctx: &Context, port: u16) -> Result<Probe<R>> {
        self.open_probe(ctx, port)
    }
    async fn admit(&self, ctx: &Context, probe: &Probe<R>) -> Result<Arc<Admitted>> {
        let route = observer::Child::route(probe);
        let permit = self
            .owner
            .admit_exchange(ctx, route.local_port, route.peer_port)?;
        let admitted = Arc::new(Admitted(Mutex::new(Some(permit))));
        probe.hold(admitted.clone());
        Ok(admitted)
    }
    async fn commit(&self, ctx: &Context, observation: &Observation) -> Result<()> {
        self.owner
            .commit(ctx, observation.clone())
            .await
            .map_err(first)
    }
}
