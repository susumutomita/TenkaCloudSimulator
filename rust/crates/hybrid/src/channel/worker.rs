//! Reads the requests, does their work and answers them.
use super::{
    Channel, HIDDEN,
    crew::Finish,
    request::{ANSWER, ANSWERS, CustomRequest, NoAnswer, PHYSICAL, REASON},
    types::performer,
    work::{Entry, Work, id},
};
use crate::{
    Input,
    clock::{Ctx, now},
    provision::{Fault, new_fault, request_seal, sealed},
};
use anyhow::{Result, bail};
use http::{Method, Request, Uri, header::HOST};
use serde_json::{Value, json};
use std::{sync::Arc, time::Duration};
use time::OffsetDateTime;
use tokio::sync::{OwnedSemaphorePermit, Semaphore, watch};

const PLACES: usize = 16; // requests that are served at the same time
const ATTEMPT: Duration = Duration::from_secs(4); // to send an answer
const RETRY: Duration = Duration::from_millis(200); // before the second attempt
const RESERVE: Duration = Duration::from_secs(12); // of a ServiceTimeout, for sending the answer

/// A time that is over is zero.
fn until(end: OffsetDateTime) -> Duration {
    Duration::try_from(end - now()).unwrap_or_default()
}

fn queue_time(text: &Value) -> OffsetDateTime {
    let text = text.as_str().unwrap_or_default();
    let milliseconds: i128 = text.parse().unwrap_or_default();
    OffsetDateTime::from_unix_timestamp_nanos(milliseconds.saturating_mul(1_000_000))
        .unwrap_or(OffsetDateTime::UNIX_EPOCH)
}

/// Whether the address took the answer or takes none any more.
fn settled(status: u16) -> bool {
    status / 100 == 2 || status / 100 == 4 && status != 408 && status != 429
}

impl Channel {
    fn place(&self, places: &Arc<Semaphore>) -> Option<OwnedSemaphorePermit> {
        self.emulator.runtime().block_on(async {
            tokio::select! {
                place = places.clone().acquire_owned() => place.ok(),
                _ = self.ctx.end() => None,
            }
        })
    }

    /// Delivers the messages of a region. Requests of different resources do not wait
    /// for each other.
    pub(super) fn serve(self: &Arc<Self>, region: &str, queue: &str) {
        let places = Arc::new(Semaphore::new(PLACES));
        while let Some(place) = self.place(&places) {
            let input = json!({"QueueUrl": queue, "MaxNumberOfMessages": 1, "WaitTimeSeconds": 5,
                "MessageSystemAttributeNames": ["SentTimestamp"]});
            let message = match self.sqs(&self.ctx, region, "ReceiveMessage", &input) {
                Ok(mut batch) => batch["Messages"].get_mut(0).map(Value::take),
                Err(_) => {
                    let _ = self.ctx.pause(Duration::from_secs(1));
                    None
                }
            };
            let Some(message) = message else {
                continue;
            };
            let (channel, region, queue) = (self.clone(), region.to_owned(), queue.to_owned());
            // Without a thread, the queue delivers the message again.
            self.crew.start("provision", move || {
                let _place = place;
                channel.deliver(&region, &queue, &message);
            });
        }
    }

    /// Answers the request of one message and deletes the message.
    fn deliver(self: &Arc<Self>, region: &str, queue: &str, message: &Value) {
        let receipt = message["ReceiptHandle"].as_str().unwrap_or_default();
        let (finished, working) = watch::channel(false);
        let _finished = Finish(finished);
        {
            let input = json!({"QueueUrl": queue, "ReceiptHandle": receipt,
                "VisibilityTimeout": HIDDEN.as_secs()});
            let (channel, region) = (self.clone(), region.to_owned());
            let ctx = self.ctx.stopped_by(working);
            self.crew.start("provision-hide", move || {
                while ctx.pause(channel.times.hidden / 3).is_ok() {
                    let _ = channel.sqs(&ctx, &region, "ChangeMessageVisibility", &input);
                }
            });
        }
        let body = message["Body"].as_str().unwrap_or_default().as_bytes();
        let sent = queue_time(&message["Attributes"]["SentTimestamp"]);
        let answered = self.answer(region, sent, body);
        if answered.is_ok() {
            let input = json!({"QueueUrl": queue, "ReceiptHandle": receipt});
            let deleted = self.sqs(&self.ctx, region, "DeleteMessage", &input);
            let mut state = self.state();
            state.requests.deleted(id(body), deleted.is_ok());
        }
    }

    /// Returns if the request needs no further delivery.
    pub(super) fn answer(&self, region: &str, sent: OffsetDateTime, message: &[u8]) -> Result<()> {
        let received = now();
        let ctx = &self.ctx;
        let Some(request) = CustomRequest::parse(message, sent).filter(|r| {
            r.stack
                .starts_with(&format!("arn:aws:cloudformation:{region}:"))
        }) else {
            return Ok(());
        };
        let Some(target) = self.answer_target(&request.answer_to) else {
            return Ok(()); // Only the pinned emulator can receive an answer.
        };
        let body = match self.result(region, &request, message) {
            Err(error) if error.is::<NoAnswer>() => return Ok(()),
            body => body?,
        };
        // Each pause and each attempt takes at most half of the time that is left, so
        // there is always time for another attempt. A request that arrives too late
        // gets one attempt: the clock of the emulator can be wrong.
        let expiry = request.expiry();
        let late = received >= expiry;
        let within = |limit: Duration| match late {
            true => limit,
            false => limit.min(until(expiry) / 2),
        };
        let (mut wait, mut next) = (until(received + self.times.pause), RETRY);
        loop {
            ctx.pause(within(wait))?;
            if self.send(&target, &body, within(ATTEMPT)) || now() >= expiry {
                return Ok(());
            }
            (wait, next) = (next, (2 * next).min(Duration::from_secs(5)));
        }
    }

    fn answer_target(&self, address: &str) -> Option<Uri> {
        let uri: Uri = address.parse().ok()?;
        let ours =
            uri.scheme_str() == Some("https") && uri.authority()?.as_str() == self.emulator.host;
        ours.then_some(uri)
    }

    fn send(&self, target: &Uri, body: &[u8], limit: Duration) -> bool {
        let request = || -> Option<Input> {
            let path = target.path_and_query().map_or("/", |path| path.as_str());
            let request = Request::builder().method(Method::PUT).uri(path);
            let request = request.header(HOST, &self.emulator.host);
            request.body(body.to_vec()).ok()
        };
        let Some(request) = request() else {
            return true;
        };
        // Nobody reads the content of this answer.
        let answer = self
            .emulator
            .send(&self.ctx.within(limit), request, 1 << 20);
        answer.is_ok_and(|answer| settled(answer.status().as_u16()))
    }

    /// Does the work of a request, or returns the answer from an earlier delivery of
    /// the same message.
    fn result(&self, region: &str, request: &CustomRequest, message: &[u8]) -> Result<Vec<u8>> {
        if let Err(fault) = self.check(request) {
            let answer = request.success(&request.physical, Default::default());
            return Ok(answer.refuse(&fault.into())?);
        }
        // The stack waits until expiry. That time includes the wait for an earlier
        // request, the work and the sending of the answer.
        let expiry = request.expiry();
        let left = until(expiry);
        let id = id(message);
        let resource = format!("{} {}", request.stack, request.logical);
        let work = Arc::new(Work::new(request.sent, expiry));
        let limit = self.times.deadline.min(left - RESERVE.min(left / 2));
        let working = self.ctx.within(limit).stopped_by(work.stopped());
        let entry = self.state().requests.enter(id, &resource, &work, now());
        let before = match entry {
            Entry::Again(known) => {
                let Ok(answer) = known.answer(&self.ctx.before_time(expiry)) else {
                    self.ctx.check()?;
                    return Err(NoAnswer.into());
                };
                return match answer {
                    Some(answer) => Ok(answer),
                    None => bail!("the work of this request did not end"),
                };
            }
            Entry::Full => bail!("there is no room for another answer"),
            Entry::New(before) => before,
        };
        let mut turn = Turn {
            channel: self,
            id,
            resource,
            work,
            answer: None,
        };
        // A stack that sends a new request has given up the ones before it.
        for other in before.iter().filter(|other| other.sent < request.sent) {
            other.stop();
        }
        for other in &before {
            let _ = other.answer(&working); // If no time is left, the work refuses it.
        }
        let answer = self.work(&working, region, request);
        self.ctx.check()?;
        turn.answer = answer.as_ref().ok().cloned();
        Ok(answer?)
    }

    /// Why a request gets no work. Such a request must not end the work for another one
    /// of the same resource, so this comes before everything else.
    fn check(&self, request: &CustomRequest) -> Result<(), Fault> {
        // The stack must be able to learn how the work ended.
        let envelope = request.success(&request.physical, Default::default());
        if request.physical.len() > PHYSICAL || envelope.encode().len() > ANSWER - REASON {
            return Err(new_fault(
                ANSWERS,
                "",
                "the IDs of the request are longer than CloudFormation allows",
            ));
        }
        let (field, kind) = if request.change.is_none() {
            ("RequestType", "unknown request type")
        } else if !request.creates() && request.physical.is_empty() {
            (
                "PhysicalResourceId",
                "an update or a deletion needs a physical resource ID",
            )
        } else if !sealed(
            request.properties.as_bytes(),
            &request_seal(
                self.emulator.secret(),
                &request.stack,
                &request.kind,
                &request.logical,
            ),
        ) {
            (
                "TenkaSeal",
                "the request does not come from a template that Tenka prepared for this stack",
            )
        } else if performer(&request.kind).is_none() {
            ("ResourceType", "unknown resource type")
        } else {
            return Ok(());
        };
        Err(new_fault(ANSWERS, field, kind))
    }

    fn work(&self, ctx: &Ctx, region: &str, request: &CustomRequest) -> Result<Vec<u8>, NoAnswer> {
        let mut kept = request.success(&request.physical, Default::default());
        let mut physical = String::new();
        let done = match performer(&request.kind) {
            Some(perform) if !ctx.ended() => perform(self, ctx, region, request, &mut physical),
            _ => Err(new_fault(
                ANSWERS,
                "ServiceTimeout",
                "too little time is left for this change",
            )
            .into()),
        };
        if physical.is_empty() {
            physical.clone_from(&kept.physical_resource_id);
        }
        let answer = done.and_then(|data| Ok(request.success(&physical, data).fit()?));
        answer.or_else(|error| {
            // A change that failed leaves the stack with the resource it had.
            if request.physical.is_empty() {
                kept.physical_resource_id = physical;
            }
            kept.refuse(&error)
        })
    }
}

/// The turn of one request. It ends even if its work panics.
struct Turn<'a> {
    channel: &'a Channel,
    id: super::work::Id,
    resource: String,
    work: Arc<Work>,
    answer: Option<Vec<u8>>,
}

impl Drop for Turn<'_> {
    fn drop(&mut self) {
        let answer = self.answer.take();
        let mut state = self.channel.state();
        state
            .requests
            .leave(self.id, &self.resource, &self.work, answer);
    }
}

#[test]
fn only_a_final_status_ends_the_attempts() {
    for (status, last) in [
        (200, true),
        (204, true),
        (403, true),
        (408, false),
        (429, false),
        (500, false),
        (302, false),
    ] {
        assert_eq!(settled(status), last, "{status}");
    }
    let sent = queue_time(&json!("1700000000123"));
    assert_eq!(sent.unix_timestamp_nanos(), 1_700_000_000_123_000_000);
    assert_eq!(queue_time(&Value::Null), OffsetDateTime::UNIX_EPOCH);
}
