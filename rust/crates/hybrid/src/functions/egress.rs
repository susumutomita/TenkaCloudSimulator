//! Carries selected HTTPS requests of Lambda functions out of the emulator. All
//! functions send to one queue, and SQS names the sender. Each execution environment
//! has its own queue of replies. Bodies that do not fit in a message are in the
//! function's own folder of a bucket. The policies name the function's session, so no
//! function reads or impersonates another one, whatever its role allows.
use super::{
    client::CONTENT,
    containers::{ANSWER, Containers, SLOTS},
    crew::Crew,
    hosts::{self, Hosts, NoAnswer},
    message::{self, Answer, NAME, Place, Queued, Request, Target},
    one_more_second,
};
use crate::{
    Input, Reply,
    clock::{self, Ctx},
    emulator::Emulator,
    form::Form,
    grants::{Grant, Grants},
    ports::{Conditions, OwnedCall, OwnedCalls, Principal},
    provision::IMAGE_HOST,
    sign::{Signature, Signer, hex},
    start::Start,
};
use anyhow::{Context, Result, ensure};
use http::{HeaderName, HeaderValue, Method, StatusCode};
use regex::Regex;
use serde::Deserialize;
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use std::{
    collections::{BTreeSet, HashMap},
    sync::{Arc, LazyLock, Mutex, MutexGuard, PoisonError, Weak},
    time::Duration,
};
use tenka_sim_rules::aws::REGIONS;
use time::OffsetDateTime;
use tokio::{
    sync::{OwnedSemaphorePermit, Semaphore, watch},
    time::Instant,
};

/// SQS accepts 1 MiB. Larger bodies go through S3.
const MESSAGE: usize = 1_000_000;
/// The layer stops waiting after this time.
pub(super) const PATIENCE: Duration = Duration::from_secs(60);
const DEADLINE: Duration = Duration::from_secs(45);
/// For the last steps of an answer, which the end of the simulator does not stop.
const LAST: Duration = Duration::from_secs(5);
/// How long a queue of replies stays without a request.
const IDLE: Duration = Duration::from_secs(3600);
const PARALLEL: usize = 16;
/// Of 50 versions of a function.
const VERSION_PAGES: usize = 100;
const MEDIA: &str = "application/x-amz-json-1.0";
/// The headers that Tenka writes when it signs a request.
const OWN_SIGNATURE: [&str; 3] = ["x-amz-content-sha256", "x-amz-date", "x-amz-security-token"];

/// The session of a Lambda function is the ID of its role and its own name.
static SENDER: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new("^AROA[A-Z0-9]{8,64}:[A-Za-z0-9_-]{1,64}$").expect("the pattern is valid")
});

/// The queue of one execution environment of a function.
pub(super) struct Replies {
    pub region: String,
    pub url: String,
    pub used: Instant,
}

#[derive(Default)]
pub(super) struct State {
    pub place: Option<Place>,
    /// The regions with a worker.
    pub regions: BTreeSet<String>,
    pub replies: HashMap<String, Replies>,
    /// Bodies of answers that the functions have had time to read then.
    stored: Vec<(Instant, String, String)>,
}

/// Evaluates conditions for the emulator. The refusal that a function told is marked,
/// so that it is not taken for a new answer.
#[derive(Clone)]
struct Told;

pub struct Egress {
    me: Weak<Self>,
    pub(super) emulator: Arc<Emulator>,
    pub(super) hosts: Hosts,
    pub(super) calls: Arc<dyn OwnedCalls>,
    pub(super) conditions: Option<Arc<dyn Conditions>>,
    /// Nothing if nobody runs container images.
    pub(super) images: Option<Arc<Containers>>,
    grants: Arc<Grants>,
    pub(super) ctx: Ctx,
    pub(super) stop: watch::Sender<bool>,
    pub(super) crew: Crew,
    slots: Arc<Semaphore>,
    patience: Duration,
    /// Held while a region gets its bucket and its queue.
    pub(super) preparing: Mutex<()>,
    pub(super) state: Mutex<State>,
}

/// Whose slot a request has.
#[derive(Clone, Copy)]
pub(super) enum Turn {
    Plain,
    /// One of the container images, until this time.
    Image(Instant),
    /// Too many events of container images wait.
    Crowded,
}

fn asks_image(request: &Request) -> bool {
    Target::parse(&request.url).is_some_and(|target| target.host == IMAGE_HOST)
}

fn is_id(text: &str) -> bool {
    text.len() == 32
        && text
            .bytes()
            .all(|byte| matches!(byte, b'0'..=b'9' | b'a'..=b'f'))
}

impl Egress {
    /// Opens the way out for functions that have one: to a selected host, to a service
    /// that Tenka owns, to a service whose conditions Tenka evaluates, or to a container
    /// image.
    pub fn open(
        start: &Start,
        hosts: Hosts,
        calls: Arc<dyn OwnedCalls>,
        conditions: Option<Arc<dyn Conditions>>,
        images: Option<Arc<Containers>>,
    ) -> Option<Arc<Self>> {
        let used = !hosts.is_empty()
            || !calls.services().is_empty()
            || conditions.is_some()
            || images.is_some();
        if !start.provisions(super::FUNCTION) || !used {
            return None;
        }
        let egress = Self::new(start, hosts, calls, conditions, images, PATIENCE);
        let me = egress.clone();
        egress.crew.start("function-resume", move || me.resume());
        Some(egress)
    }

    pub(super) fn new(
        start: &Start,
        hosts: Hosts,
        calls: Arc<dyn OwnedCalls>,
        conditions: Option<Arc<dyn Conditions>>,
        images: Option<Arc<Containers>>,
        patience: Duration,
    ) -> Arc<Self> {
        let (stop, stopped) = watch::channel(false);
        Arc::new_cyclic(|me| Self {
            me: me.clone(),
            emulator: start.emulator.clone(),
            hosts,
            calls,
            conditions,
            images,
            grants: start.grants.clone(),
            ctx: Ctx::until_stopped(start.stop.clone()).stopped_by(stopped),
            stop,
            crew: Crew::default(),
            slots: Arc::new(Semaphore::new(PARALLEL)),
            patience,
            preparing: Mutex::default(),
            state: Mutex::default(),
        })
    }

    pub(super) fn state(&self) -> MutexGuard<'_, State> {
        self.state.lock().unwrap_or_else(PoisonError::into_inner)
    }

    pub(super) fn sqs(
        &self,
        ctx: &Ctx,
        region: &str,
        operation: &str,
        input: &Value,
    ) -> Result<Value> {
        let target = format!("AmazonSQS.{operation}");
        self.emulator
            .json(ctx, region, "sqs", MEDIA, &target, input)
    }

    /// Creates a queue and returns its URL.
    pub(super) fn create_queue(&self, ctx: &Ctx, region: &str, input: &Value) -> Result<String> {
        let created = self.sqs(ctx, region, "CreateQueue", input)?;
        let url = created["QueueUrl"].as_str().unwrap_or_default();
        ensure!(!url.is_empty(), "no queue");
        Ok(url.into())
    }

    pub(super) fn object(
        &self,
        ctx: &Ctx,
        region: &str,
        method: Method,
        key: &str,
        body: Option<Vec<u8>>,
    ) -> Result<Vec<u8>> {
        // Every caller has an account already.
        let bucket = self.bucket(region);
        let path = format!("{bucket}/{key}");
        let (data, status) = self.emulator.rest(
            ctx,
            region,
            "s3",
            method.clone(),
            &path,
            Form::default(),
            body,
        )?;
        ensure!(
            status < 300,
            "the AWS Emulator refused {method} of an object (HTTP {status})"
        );
        Ok(data)
    }

    fn bucket(&self, region: &str) -> String {
        let place = self.state().place.clone();
        place.unwrap_or_default().bucket(region)
    }

    pub(super) fn serve(self: Arc<Self>, region: String, queue: String) {
        #[derive(Default, Deserialize)]
        #[serde(default, rename_all = "PascalCase")]
        struct Batch {
            messages: Vec<Queued>,
        }
        let question = json!({"QueueUrl": queue, "MaxNumberOfMessages": 10, "WaitTimeSeconds": 5,
            "MessageSystemAttributeNames": ["SenderId", "SentTimestamp", "ApproximateFirstReceiveTimestamp"]});
        while !self.ctx.ended() {
            self.retire(&region);
            let call = self.ctx.within(Duration::from_secs(20));
            let batch = self.sqs(&call, &region, "ReceiveMessage", &question);
            let received = Instant::now();
            let Ok(batch) = batch.and_then(|batch| Ok(serde_json::from_value::<Batch>(batch)?))
            else {
                one_more_second(&self.ctx);
                continue;
            };
            for message in batch.messages {
                // Delete first: a request that changes something must not run twice, and
                // its headers can hold credentials.
                let receipt = json!({"QueueUrl": queue, "ReceiptHandle": message.receipt_handle});
                if self
                    .sqs(&self.ctx, &region, "DeleteMessage", &receipt)
                    .is_err()
                {
                    continue;
                }
                let Ok(request) = serde_json::from_str(&message.body) else {
                    continue;
                };
                // A container image may call other functions. Its own function would hold
                // a slot that they need, so events of images have their own. There are
                // more than events, so the ones that run can ask for their answers.
                let images = self.images.as_ref().filter(|_| asks_image(&request));
                let own = images.map(|images| images.slots.clone().try_acquire_owned().ok());
                let turn = match &own {
                    None => Turn::Plain,
                    Some(None) => Turn::Crowded,
                    // The stand-in's patience also covers the time before this process
                    // took the request.
                    Some(Some(_)) => {
                        Turn::Image(received + ANSWER.saturating_sub(message.waited()))
                    }
                };
                let Some(slot) = own.flatten().or_else(|| self.take(&self.slots)) else {
                    return;
                };
                let (me, region) = (self.clone(), region.clone());
                self.crew.start("function-request", move || {
                    let sender = &message.attributes.sender_id;
                    me.answer(&region, sender, message.sent(), request, turn);
                    drop(slot);
                });
            }
        }
    }

    /// Waits for a place. Nothing if the simulator stops.
    fn take(&self, slots: &Arc<Semaphore>) -> Option<OwnedSemaphorePermit> {
        self.emulator.runtime().block_on(async {
            tokio::select! {
                slot = slots.clone().acquire_owned() => slot.ok(),
                _ = self.ctx.end() => None,
            }
        })
    }

    /// Deletes the queues of environments that sent nothing for a long time, and the
    /// bodies of answers that are not needed any more.
    fn retire(&self, region: &str) {
        let (mut idle, mut read) = (Vec::new(), Vec::new());
        {
            let mut state = self.state();
            state.replies.retain(|_, queue| {
                let old = queue.region == region && queue.used.elapsed() > IDLE;
                if old {
                    idle.push(queue.url.clone());
                }
                !old
            });
            state.stored.retain(|(since, place, key)| {
                let old = place == region && since.elapsed() >= self.patience;
                if old {
                    read.push(key.clone());
                }
                !old
            });
        }
        for url in idle {
            let _ = self.sqs(&self.ctx, region, "DeleteQueue", &json!({"QueueUrl": url}));
        }
        for key in read {
            let _ = self.object(&self.ctx, region, Method::DELETE, &key, None);
        }
    }

    pub(super) fn answer(
        &self,
        region: &str,
        sender: &str,
        sent: OffsetDateTime,
        mut request: Request,
        turn: Turn,
    ) {
        if !SENDER.is_match(sender) || !is_id(&request.id) || !is_id(&request.environment) {
            return;
        }
        let ctx = self.ctx.within(DEADLINE);
        // Without a way to answer, the request must have no effect.
        let Ok(caller) = self.calls.caller(&ctx, region, sender) else {
            return;
        };
        if !self.is_function(&ctx, region, &caller) {
            return;
        }
        let queue = self.reply_queue(&ctx, region, sender, &caller, &request.environment);
        let Ok(queue) = queue else { return };
        let folder = format!("{sender}/{}/", request.id);
        let mut whole = true;
        if request.stored {
            let key = format!("{folder}request");
            let body = self.object(&ctx, region, Method::GET, &key, None);
            let gone = self.object(&ctx, region, Method::DELETE, &key, None);
            whole = gone.is_ok();
            match body {
                Ok(body) => request.body = body,
                Err(_) => whole = false,
            }
        }
        let id = request.id.clone();
        let mut answer = if self.grants.limits(sender, sent) {
            Answer::failed(format_args!(
                "a session with the name of this function has policies, tags or MFA that cannot be evaluated. Assume the role with another session name"
            ))
        } else if whole {
            self.send(&ctx, region, sender, &caller, request, turn)
        } else {
            Answer::failed(format_args!("cannot read the request body"))
        };
        // The function waits for an answer even while this process stops.
        let late = Ctx::lasting(LAST);
        answer.id = id;
        let mut data = json!(answer).to_string();
        if data.len() > MESSAGE {
            let key = format!("{folder}response");
            let body = answer.body.take().unwrap_or_default();
            if self
                .object(&late, region, Method::PUT, &key, Some(body))
                .is_ok()
            {
                answer.stored = true;
            } else {
                let id = std::mem::take(&mut answer.id);
                answer = Answer::failed(format_args!("cannot store the response body"));
                answer.id = id;
            }
            data = json!(answer).to_string();
            let read = (Instant::now(), region.to_owned(), key);
            self.state().stored.push(read);
        }
        let message = json!({"QueueUrl": queue, "MessageBody": data});
        let _ = self.sqs(&late, region, "SendMessage", &message);
    }

    /// Whether the caller can be a function of the region. Every principal of the
    /// account can send a message, and only a function has its own name as the name of
    /// its session. A published version keeps the role that the function had.
    fn is_function(&self, ctx: &Ctx, region: &str, caller: &Principal) -> bool {
        let resource = format!("/2015-03-31/functions/{}", caller.session);
        let read = |path: &str, query: Form| -> Option<Value> {
            let answer = self
                .emulator
                .rest(ctx, region, "lambda", Method::GET, path, query, None);
            let (data, status) = answer.ok()?;
            (status == 200)
                .then(|| serde_json::from_slice(&data).ok())
                .flatten()
        };
        let Some(latest) = read(&resource, Form::default()) else {
            return false;
        };
        if latest["Configuration"]["Role"] == caller.arn.as_str() {
            return true;
        }
        let versions = format!("{resource}/versions");
        let mut query = Form::default();
        for _ in 0..VERSION_PAGES {
            let Some(page) = read(&versions, query.clone()) else {
                return false;
            };
            let mut roles = page["Versions"].as_array().into_iter().flatten();
            if roles.any(|version| version["Role"] == caller.arn.as_str()) {
                return true;
            }
            match page["NextMarker"].as_str() {
                None | Some("") => return false,
                Some(next) => query.set("Marker", next),
            }
        }
        false
    }

    /// The queue of an environment. Its name follows from the session, so that no
    /// function can name the queue of another one.
    fn reply_queue(
        &self,
        ctx: &Ctx,
        region: &str,
        sender: &str,
        caller: &Principal,
        environment: &str,
    ) -> Result<String> {
        let digest = Sha256::digest(format!("{sender}/{environment}"));
        let name = format!("{NAME}-{}", hex(&digest[..16]));
        let key = format!("{region}/{name}");
        let mut state = self.state();
        if let Some(queue) = state.replies.get_mut(&key) {
            queue.used = Instant::now();
            return Ok(queue.url.clone());
        }
        let place = state.place.as_ref().context("no account yet")?;
        let arn = message::session_arn(caller);
        let policy = place.replies(region, message::account_of(caller), &name, &arn);
        // A reply is read once and then expires, which saves the function a call.
        let input = json!({"QueueName": name, "Attributes": {"Policy": policy,
            "MessageRetentionPeriod": PATIENCE.as_secs().to_string(), "VisibilityTimeout": "43200"}});
        let url = self
            .create_queue(ctx, region, &input)
            .context("cannot create a queue of replies")?;
        state.replies.remove(&url); // from an earlier process
        let queue = Replies {
            region: region.into(),
            url: url.clone(),
            used: Instant::now(),
        };
        state.replies.insert(key, queue);
        Ok(url)
    }

    fn send(
        &self,
        ctx: &Ctx,
        region: &str,
        sender: &str,
        caller: &Principal,
        request: Request,
        turn: Turn,
    ) -> Answer {
        let Some(target) = Target::parse(&request.url) else {
            return Answer::unknown();
        };
        if let Some((service, region)) = self.owned(&target.host) {
            return self.call(ctx, region, service, caller, &request);
        }
        if let Some(conditions) = &self.conditions
            && request.refusal.is_some()
            && hosts::aws_zone(&target.host)
        {
            return judge(conditions.as_ref(), ctx, sender, request, &target);
        }
        if let Some(images) = self.images.as_ref().filter(|_| target.host == IMAGE_HOST) {
            let end = match turn {
                Turn::Image(end) => end,
                Turn::Plain | Turn::Crowded => {
                    return Answer::failed(format_args!(
                        "{SLOTS} requests for container images wait already"
                    ));
                }
            };
            return images.serve(&ctx.before(end), region, caller, &request, target.path());
        }
        match hosts::find(&self.hosts, &target.host) {
            Some(host) => reach(&host, ctx, request, &target),
            None => Answer::unknown(),
        }
    }

    /// The service of Tenka and its region behind a host name of AWS.
    fn owned<'a>(&self, host: &'a str) -> Option<(&'a str, &'a str)> {
        let (service, rest) = host.split_once('.')?;
        let region = rest.strip_suffix(".amazonaws.com")?;
        (self.calls.serves(service) && REGIONS.contains(&region)).then_some((service, region))
    }

    /// Sends a request to a service that Tenka owns.
    fn call(
        &self,
        ctx: &Ctx,
        region: &str,
        service: &str,
        caller: &Principal,
        request: &Request,
    ) -> Answer {
        let stated = |(name, _): &&(String, String)| name.eq_ignore_ascii_case("x-amz-target");
        let target = request.headers.iter().rfind(stated);
        let call = OwnedCall {
            region,
            service,
            target: target.map_or("", |(_, target)| target),
            session: &caller.session,
            body: request.body.clone(),
        };
        let Ok(method) = request.method.parse() else {
            return Answer::failed(format_args!("invalid request"));
        };
        received(service, self.calls.call(ctx, caller, &method, call))
    }

    pub(super) fn myself(&self) -> Option<Arc<Self>> {
        self.me.upgrade()
    }
}

/// The response of a service, whose size nobody has bounded yet.
fn received(name: &str, reply: Reply) -> Answer {
    if reply.body().len() > CONTENT {
        return too_large(name);
    }
    Answer::of(reply)
}

fn too_large(name: &str) -> Answer {
    Answer::failed(format_args!("the response of {name} has more than 6 MiB"))
}

/// Sends a request to the host that the operator chose for its name.
fn reach(host: &hosts::Host, ctx: &Ctx, request: Request, target: &Target) -> Answer {
    let name = &target.host;
    let invalid = || Answer::failed(format_args!("invalid request"));
    let method = match request.method.as_str() {
        "" => Ok(Method::GET),
        method => Method::from_bytes(method.as_bytes()),
    };
    let (Some(uri), Ok(method)) = (target.at(&host.address), method) else {
        return invalid();
    };
    if matches!(method, Method::CONNECT | Method::TRACE) {
        return invalid();
    }
    let unreachable =
        |reason: String| Answer::failed(format_args!("cannot reach {name}: {reason}"));
    let headers = match message::outbound(&request.headers) {
        Ok(headers) => headers,
        Err(reason) => return unreachable(reason),
    };
    let mut outbound = Input::new(request.body);
    *outbound.method_mut() = method;
    *outbound.uri_mut() = uri;
    *outbound.headers_mut() = headers;
    match host.way.send(ctx, outbound) {
        Ok(reply) => received(name, reply),
        Err(NoAnswer::Unreachable(_)) if ctx.ended() => {
            Answer::refused("timed_out", format_args!("{name} did not answer in time"))
        }
        Err(NoAnswer::Unreachable(reason)) => unreachable(reason),
        Err(NoAnswer::Broken) => Answer::failed(format_args!("cannot read the response of {name}")),
        Err(NoAnswer::Large) => too_large(name),
    }
}

/// The request as it goes to the emulator once more, without what the function signed,
/// and the region and the service of its signature.
fn repeated(request: &Request, target: &Target) -> Option<(Input, Signature)> {
    let (region, service) = request.scope.split_once('/')?;
    let named = !service.is_empty()
        && service.len() <= 64
        && service
            .bytes()
            .all(|byte| matches!(byte, b'a'..=b'z' | b'0'..=b'9' | b'-'));
    if !REGIONS.contains(&region) || !named || service == "execute-api" {
        return None;
    }
    let now = clock::now();
    let mut sent = Input::new(request.body.clone());
    *sent.method_mut() = request.method.parse().ok()?;
    *sent.uri_mut() = target.at(&target.host)?;
    let headers = sent.headers_mut();
    headers.insert("x-amz-date", clock::stamp(now).parse().ok()?);
    for (name, value) in &request.headers {
        let name = name.to_ascii_lowercase();
        let goes = matches!(name.as_str(), "content-type" | "content-encoding")
            || name.starts_with("x-amz-") && !OWN_SIGNATURE.contains(&name.as_str());
        if goes {
            let name = HeaderName::from_bytes(name.as_bytes()).ok()?;
            headers.append(name, HeaderValue::from_str(value).ok()?);
        }
    }
    Some((sent, Signature::fresh(service, region, now)))
}

/// Sends a request again that the emulator refused only because it cannot evaluate a
/// condition, as Tenka does for a role that sends its requests here. The function tells
/// what the emulator refused. It gains nothing if that is wrong, because the conditions
/// of its role decide about just this permission. A refusal for every resource counts
/// as one that names none: otherwise a denial of the resource that the function really
/// uses would seem to be about another one. Without a status in the reply, the function
/// keeps the first answer.
fn judge(
    conditions: &dyn Conditions,
    ctx: &Ctx,
    sender: &str,
    request: Request,
    target: &Target,
) -> Answer {
    let mut session = Grant::operator(&Signer {
        key: String::new(),
        secret: String::new(),
        token: String::new(),
    });
    session.session = sender.into();
    session.told = true;
    let Some((sent, signature)) = repeated(&request, target)
        .filter(|(sent, signature)| conditions.repeatable(sent, signature, &session))
    else {
        return Answer::failed(format_args!(
            "nobody evaluates the conditions for this request"
        ));
    };
    let refusal = request.refusal.unwrap_or_default();
    let mut first = Reply::new(refusal.body);
    *first.status_mut() = StatusCode::from_u16(refusal.status).unwrap_or(StatusCode::BAD_REQUEST);
    if let Ok(kind) = HeaderValue::from_str(&refusal.kind) {
        first.headers_mut().insert("x-amzn-errortype", kind);
    }
    first.extensions_mut().insert(Told);
    match conditions.repeat(ctx, &sent, &signature, &session, &request.body, first) {
        Err(_) => Answer::failed(format_args!("cannot reach the AWS Emulator")),
        Ok(reply) if reply.extensions().get::<Told>().is_some() => Answer::failed(format_args!(
            "the policies of the role do not allow this request"
        )),
        Ok(reply) => received(&signature.service, reply),
    }
}
