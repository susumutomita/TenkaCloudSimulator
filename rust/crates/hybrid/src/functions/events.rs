//! The events of container images: each one is run once, however often its stand-in asks
//! for the answer.
use super::{
    containers::{Containers, Taken},
    environment::{Environment, GRACE},
    fault::Fault,
    hosted::{Hosted, Invocation, Told},
    message::{Answer, Request, account_of},
    pool::{Phase, Seat},
};
use crate::{
    Reply,
    clock::{self, Ctx},
    ports::Principal,
};
use anyhow::{Context, Result, anyhow};
use serde_json::{json, value::RawValue};
use std::{sync::Arc, time::Duration};
use time::OffsetDateTime;
use tokio::{sync::watch, time::Instant};

/// With the way there and back, this fills eight polls of the stand-in. It has 256
/// calls for 15 minutes.
pub const ANSWER: Duration = Duration::from_secs(38);
/// What an answer needs to reach the function before Lambda ends it.
const MARGIN: Duration = Duration::from_millis(700);
/// The longest timeout of a function in Lambda.
const EVENT: Duration = Duration::from_secs(900);
/// At once.
const EVENTS_PER_FUNCTION: usize = 64;
const EVENTS: usize = 256;
/// For the requests of stand-ins.
pub const SLOTS: usize = 2 * EVENTS;

/// An event from its request until its answer is taken. It counts for `EVENTS` all
/// the time, though several requests can wait for it.
pub(super) struct Call {
    told: watch::Sender<Option<Told>>,
    taken: watch::Sender<bool>,
}

impl Containers {
    /// Answers a stand-in. SQS has named the caller, so a function reaches only its own
    /// image and its own events. An event may take 15 minutes, which is longer than one
    /// request may wait: `ctx` says how long.
    pub(super) fn serve(
        &self,
        ctx: &Ctx,
        region: &str,
        caller: &Principal,
        request: &Request,
        path: &str,
    ) -> Answer {
        let event = serde_json::from_slice::<Invocation>(&request.body);
        let event = event.ok().filter(|event| {
            request.method == "POST" && matches!(path, "/invoke" | "/wait") && !event.id.is_empty()
        });
        let Some(event) = event else {
            return Answer::failed(format_args!("invalid request for a container image"));
        };
        let function = format!("{region} {} {} ", caller.id, caller.session);
        let key = format!("{function}{}", event.id);
        let mut state = self.state();
        let mut call = state.calls.get(&key).cloned();
        if call.is_none() && path == "/invoke" && !self.ctx.ended() {
            let own = state.calls.keys().filter(|key| key.starts_with(&function));
            let (own, all) = (own.count(), state.calls.len());
            if own >= EVENTS_PER_FUNCTION {
                return Answer::failed(format_args!(
                    "{own} events of this container image wait already"
                ));
            }
            if all >= EVENTS {
                return Answer::failed(format_args!(
                    "{all} events of container images wait already"
                ));
            }
            let started = Arc::new(Call {
                told: watch::Sender::new(None),
                taken: watch::Sender::new(false),
            });
            state.calls.insert(key.clone(), started.clone());
            call = Some(started.clone());
            self.begin(started, key.clone(), region, caller, event);
        }
        drop(state);
        let Some(call) = call else {
            return Answer::failed(format_args!("unknown event of a container image"));
        };
        let mut told = call.told.subscribe();
        let _ = self.wait(ctx, told.wait_for(Option::is_some));
        let told = call.told.borrow().clone();
        if told.is_some() {
            self.dismiss(&key, &call);
        }
        let told = told.unwrap_or_else(|| Told {
            running: true,
            ..Told::default()
        });
        let reply = Reply::new(json!(told).to_string().into_bytes());
        let (mut head, body) = reply.into_parts();
        let media = http::HeaderValue::from_static("application/json");
        head.headers.insert("content-type", media);
        Answer::of(Reply::from_parts(head, body))
    }

    fn begin(
        &self,
        call: Arc<Call>,
        key: String,
        region: &str,
        caller: &Principal,
        event: Invocation,
    ) {
        let Some(me) = self.me.upgrade() else { return };
        let (region, caller) = (region.to_owned(), caller.clone());
        self.crew.start("function-event", move || {
            let told = me.run(&region, &caller, event);
            call.told.send_replace(Some(told));
            // A request that got no answer may come back.
            let mut taken = call.taken.subscribe();
            let minute = me.ctx.within(Duration::from_secs(60));
            let _ = me.wait(&minute, taken.wait_for(|taken| *taken));
            me.dismiss(&key, &call);
        });
    }

    /// Makes room for another event.
    fn dismiss(&self, key: &str, call: &Arc<Call>) {
        let mut state = self.state();
        if state
            .calls
            .get(key)
            .is_some_and(|known| Arc::ptr_eq(known, call))
        {
            state.calls.remove(key);
            call.taken.send_replace(true);
        }
    }

    /// Handles one event.
    fn run(&self, region: &str, caller: &Principal, mut event: Invocation) -> Told {
        let begun = clock::now();
        let id = event.id.clone();
        let fault = |fault: Fault| Told {
            error: Some(fault.told(&id)),
            ..Told::default()
        };
        // The image has the credentials of the stand-in, and could state any time.
        let mut limit = |longest: Duration| {
            let latest = milliseconds(begun + longest);
            event.deadline = event.deadline.min(latest);
            (
                self.ctx.before_time(time_of(event.deadline) - MARGIN),
                event.deadline,
            )
        };
        let (ctx, _) = limit(EVENT);
        let function = match self.lookup(&ctx, region, caller) {
            Ok(function) => Arc::new(function),
            Err(reason) => return fault(Fault::ours(reason)),
        };
        let (ctx, deadline) = limit(function.timeout);
        let event = Arc::new(event);
        let stops = || fault(Fault::ours("the simulator stops"));
        let own = match self.take(&ctx, &function, caller, &event) {
            Taken::Failed(own) => {
                let reason = own.fault.get().cloned().unwrap_or_default();
                return Told {
                    log: own.log.take(),
                    ..fault(reason)
                };
            }
            _ if self.ctx.ended() => return stops(),
            Taken::Late => {
                return Told {
                    expired: true,
                    log: "TenkaCloud Simulator: the container was not ready before the timeout of the function. It keeps starting for the next event.\n".into(),
                    ..Told::default()
                };
            }
            Taken::Ready(own) => own,
        };
        let outcome = own.runtime.invoke(&event);
        // The sender is in the runtime until it answers.
        let outcome = self.wait(&ctx, outcome).and_then(Result::ok);
        let finished = outcome.is_some();
        if finished {
            std::thread::sleep(GRACE);
        }
        let log = own.log.take();
        let told = match outcome {
            None if self.ctx.ended() => stops(),
            None => Told {
                expired: true,
                ..Told::default()
            },
            Some(Err(reason)) => fault(reason),
            Some(Ok(payload)) if payload.is_empty() => Told::default(),
            Some(Ok(payload)) => match serde_json::from_slice::<Box<RawValue>>(&payload) {
                Ok(payload) => Told {
                    payload: Some(payload),
                    ..Told::default()
                },
                Err(_) => fault(Fault::ours("the container image did not answer with JSON")),
            },
        };
        if let Some(me) = self.me.upgrade() {
            self.crew.start("function-reuse", move || {
                me.reuse(&own, finished, time_of(deadline));
            });
        }
        Told { log, ..told }
    }

    /// Offers an environment to the next event once its runtime and all of its
    /// extensions ask for one. The answer does not wait for that. As in Lambda, the
    /// timeout of the function includes the work of the extensions.
    fn reuse(&self, own: &Arc<Environment>, finished: bool, deadline: OffsetDateTime) {
        let limit = self.ctx.before_time(deadline);
        let ready = finished && matches!(self.wait(&limit, own.runtime.ready()), Some(Ok(())));
        let mut state = self.state();
        let busy = |seat: &&mut Seat<Environment>| {
            Arc::ptr_eq(&seat.own, own) && seat.phase == Phase::Busy
        };
        let Some(seat) = state.pool.seats.iter_mut().find(busy) else {
            return; // The end of the simulator was faster.
        };
        (seat.phase, seat.used) = (Phase::Waiting, Instant::now());
        let id = seat.id;
        if !ready {
            self.retire(&mut state, id); // Lambda, too, starts again after a timeout.
        }
        drop(state);
        self.changed();
    }

    /// Reads the function of a session from the emulator.
    fn lookup(&self, ctx: &Ctx, region: &str, caller: &Principal) -> Result<Hosted> {
        let (begun, name) = (Instant::now(), &caller.session);
        let (description, _) = self.emulator.function(ctx, region, name)?;
        let description = description
            .with_context(|| format!("the AWS Emulator does not describe the function {name}"))?;
        let (key, arn) = description.of_caller(caller).with_context(|| {
            format!("the function {name} is not the stand-in of a container image")
        })?;
        let known = self.state().stand_ins.get(arn).cloned();
        let code = match known.filter(|(known, _)| *known == key) {
            Some((_, code)) => code,
            None => {
                let code = self.emulator.stand_in(ctx, &description);
                let code = code.map_err(|reason| anyhow!("the function {name} {reason}"))?;
                let entry = (key.clone(), code.clone());
                self.state().stand_ins.insert(arn.into(), entry);
                code
            }
        };
        let account = account_of(caller);
        Ok(description.hosted(region, account, key, code, begun))
    }
}

fn milliseconds(at: OffsetDateTime) -> i64 {
    at.unix_timestamp() * 1000 + i64::from(at.millisecond())
}

/// A time that does not exist is over.
fn time_of(milliseconds: i64) -> OffsetDateTime {
    OffsetDateTime::from_unix_timestamp_nanos(i128::from(milliseconds) * 1_000_000)
        .unwrap_or(OffsetDateTime::UNIX_EPOCH)
}
