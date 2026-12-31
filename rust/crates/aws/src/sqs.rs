//! Regional SQS JSON 1.0. Each receive attempt owns one transaction;
//! release both the transaction and the process mutex between polls.
mod input;
mod output;
pub(crate) mod store;
use crate::parameters::wire::encode;
use http::{Request, Response};
use input::Form;
use rusqlite::Connection;
use serde_json::{Value, json};
use std::{sync::Mutex, time::Duration};
use tenka_sim_core::{
    Host,
    policy::{ADMINISTRATOR, Decision, Identities},
};
use tenka_sim_rules::{aws::REGIONS, sqs as rules};
type Input = Request<Vec<u8>>;
#[derive(Debug)]
pub(crate) struct Error(pub(crate) &'static str, pub(crate) String);
type Result<T> = std::result::Result<T, Error>;
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        internal()
    }
}
impl From<(&'static str, &'static str)> for Error {
    fn from((code, message): (&'static str, &'static str)) -> Self {
        Self(code, message.into())
    }
}
fn internal() -> Error {
    Error(
        "InternalError",
        "Simulator queue state operation failed.".into(),
    )
}
fn invalid(text: &str) -> Error {
    Error("InvalidParameterValue", text.into())
}
fn unsupported(name: &str) -> Error {
    Error(
        "InvalidAttributeName",
        format!("Unsupported queue attribute: {name}"),
    )
}
pub(crate) fn validate_body(text: &str) -> Result<()> {
    rules::body(text).map_err(Into::into)
}
fn validate_entries(entries: &[store::Entry]) -> Result<()> {
    rules::batch(
        entries
            .iter()
            .map(|e| (e.id.as_str(), e.receipt_handle.as_str())),
    )
    .map_err(Into::into)
}
pub fn capabilities() -> Value {
    serde_json::from_str(include_str!("sqs/capabilities.json")).expect("SQS capabilities")
}
fn field<'a>(r: &'a Input, key: &str) -> &'a str {
    r.headers()
        .get(key)
        .map_or("", |h| h.to_str().unwrap_or("\u{fffd}"))
}
pub fn matches(r: &Input) -> bool {
    field(r, "x-amz-target").starts_with(rules::TARGET)
}
fn region(r: &Input) -> Result<&str> {
    if r.method() != "POST"
        || r.uri().path() != "/"
        || r.uri().query().is_some_and(|s| !s.is_empty())
    {
        return Err(invalid(
            "Use the regional root POST endpoint without query parameters.",
        ));
    }
    let auth = field(r, "authorization");
    let credential = auth.split_once("Credential=").map_or("", |(_, s)| s);
    if !auth.is_empty() && !credential.starts_with("TCSIM") {
        return Err(Error(
            "AccessDenied",
            "Use unsigned requests or dummy TCSIM credentials.".into(),
        ));
    }
    if !field(r, "x-amz-security-token").is_empty() {
        return Err(invalid("Session tokens are not supported."));
    }
    let selected = field(r, "x-simulator-region");
    let parts: Vec<_> = credential.split('/').take(4).collect();
    let region = if parts.len() == 4 {
        if !selected.is_empty() && selected != parts[2] {
            return Err(invalid("Region header and credential scope disagree."));
        }
        parts[2]
    } else if selected.is_empty() {
        "us-east-1"
    } else {
        selected
    };
    if !REGIONS.contains(&region) {
        return Err(invalid("Unsupported simulator region."));
    }
    Ok(region)
}

pub fn handle(
    db: &Mutex<Connection>,
    host: &dyn Host,
    principal: &str,
    r: &Input,
) -> Response<Vec<u8>> {
    let mut decision = None;
    let mut builder = Response::builder().header("content-type", "application/x-amz-json-1.0");
    let mut text = match dispatch(db, host, principal, r, &mut decision) {
        Ok(body) => body,
        Err(Error(code, message)) => {
            let status = match code {
                "InternalError" => 500,
                "AccessDenied" => 403,
                "UnknownOperationException" => 501,
                _ => 400,
            };
            builder = builder.status(status);
            if r.body().len() > rules::REQUEST_LIMIT
                && r.version() == http::Version::HTTP_11
                && message == "SQS requests are limited to 320 KiB."
            {
                builder = builder.header("connection", "close")
            }
            encode(&json!({"__type":code,"Message":message}))
        }
    };
    if let Some(d) = decision {
        builder = builder.header("x-simulator-iam-decision", d)
    }
    text.push('\n');
    builder
        .body(text.into_bytes())
        .expect("static queue response headers")
}
fn dispatch(
    state: &Mutex<Connection>,
    host: &dyn Host,
    principal: &str,
    r: &Input,
    header: &mut Option<&'static str>,
) -> Result<String> {
    let region = region(r)?;
    let op = field(r, "x-amz-target")
        .strip_prefix(rules::TARGET)
        .unwrap_or_default();
    let q = input::parse(op, r.body())?;
    let name = if q.queue_url.is_empty() {
        &q.queue_name
    } else {
        rules::from_url(&q.queue_url)
    };
    let action = if op == "DeleteMessageBatch" {
        "DeleteMessage"
    } else {
        op
    };
    let resource = if op == "ListQueues" || name.is_empty() {
        "*".into()
    } else {
        rules::arn(region, name)
    };
    let mut db = state.lock().map_err(|_| internal())?;
    let snapshot = Identities::snapshot_in(
        &db,
        if principal.is_empty() {
            ADMINISTRATOR
        } else {
            principal
        },
    )
    .map_err(|_| internal())?;
    let decision = snapshot.decision(&format!("sqs:{action}"), &resource);
    *header = Some(decision.as_str());
    if decision != Decision::Allowed {
        return Err(Error(
            "AccessDenied",
            format!("IAM evaluation: {}", decision.as_str()),
        ));
    }
    let scheme = if r.uri().scheme_str() == Some("https") {
        "https"
    } else {
        "http"
    };
    let authority = r
        .uri()
        .authority()
        .map_or_else(|| field(r, "host"), |a| a.as_str());
    let url = |name: &str| format!("{scheme}://{authority}/000000000000/{name}");
    match op {
        "CreateQueue" => {
            let queue = input::queue(region, &q)?;
            let tx = db.transaction()?;
            store::create(&tx, host, region, queue)?;
            tx.commit()?;
            return Ok(encode(&json!({"QueueUrl":url(name)})));
        }
        "ListQueues" => return output::list(&db, region, &q, url),
        "DeleteQueue" => {
            if !rules::name(name) {
                return Err(invalid("Invalid queue URL."));
            }
            let tx = db.transaction()?;
            store::delete(&tx, region, name)?;
            tx.commit()?;
            return Ok("{}".into());
        }
        "DeleteMessageBatch" => {
            let tx = db.transaction()?;
            let batch = store::delete_batch(&tx, host, region, name, &q.entries)?;
            tx.commit()?;
            return Ok(encode(&batch));
        }
        _ => {}
    }
    if !rules::name(name) {
        return Err(invalid(
            "Use a queue name of 1–80 letters, digits, hyphens or underscores; FIFO (.fifo) queues are not simulated.",
        ));
    }
    let queue = store::get(&db, region, name)?;
    match op {
        "GetQueueUrl" => Ok(encode(&json!({"QueueUrl":url(name)}))),
        "GetQueueAttributes" => {
            let tx = db.transaction()?;
            let counts = store::counts(&tx, host, region, name)?;
            tx.commit()?;
            output::attributes(&queue, counts, &q.names)
        }
        "ReceiveMessage" => {
            drop(db);
            receive(state, host, &queue, &q, r)
        }
        "SendMessage" => {
            validate_body(&q.body)?;
            if q.delay.is_some_and(|n| !(0..=900).contains(&n)) {
                return Err(invalid("DelaySeconds must be 0–900 seconds."));
            }
            input::validate_attrs(&q.attrs)?;
            let tx = db.transaction()?;
            let m = store::send(
                &tx,
                host,
                region,
                name,
                &q.body,
                Some(&q.attrs),
                q.delay.unwrap_or(-1),
            )?;
            tx.commit()?;
            let mut out = json!({"MessageId":m.id,"MD5OfMessageBody":m.md5_of_body});
            if !m.md5_of_attributes.is_empty() {
                out["MD5OfMessageAttributes"] = m.md5_of_attributes.into()
            }
            Ok(encode(&out))
        }
        "DeleteMessage" => {
            if q.receipt.is_empty() {
                return Err(invalid("ReceiptHandle is required."));
            }
            let tx = db.transaction()?;
            store::delete_message(&tx, host, region, name, &q.receipt)?;
            tx.commit()?;
            Ok("{}".into())
        }
        "ChangeMessageVisibility" => {
            let timeout = q
                .visibility
                .filter(|_| !q.receipt.is_empty())
                .ok_or_else(|| invalid("ReceiptHandle and VisibilityTimeout are required."))?;
            visibility(timeout)?;
            let tx = db.transaction()?;
            store::change_visibility(&tx, host, region, name, &q.receipt, timeout)?;
            tx.commit()?;
            Ok("{}".into())
        }
        _ => Err(internal()),
    }
}
fn visibility(n: i64) -> Result<i64> {
    if (0..=43200).contains(&n) {
        Ok(n)
    } else {
        Err(invalid("VisibilityTimeout must be 0–43200 seconds."))
    }
}
fn receive(
    state: &Mutex<Connection>,
    host: &dyn Host,
    queue: &store::Queue,
    q: &Form,
    r: &Input,
) -> Result<String> {
    let max = q.max.unwrap_or(1);
    if !(1..=10).contains(&max) {
        return Err(invalid("MaxNumberOfMessages must be 1–10."));
    }
    let timeout = visibility(q.visibility.unwrap_or(queue.visibility_timeout))?;
    if !(0..=20).contains(&q.wait) {
        return Err(invalid("WaitTimeSeconds must be 0–20."));
    }
    let deadline = host.elapsed() + Duration::from_secs(q.wait as u64);
    loop {
        if r.extensions()
            .get::<std::sync::Arc<std::sync::atomic::AtomicBool>>()
            .is_some_and(|c| c.load(std::sync::atomic::Ordering::Acquire))
        {
            return Ok("{}".into());
        }
        let messages = {
            let mut db = state.lock().map_err(|_| internal())?;
            let tx = db.transaction()?;
            let rows = store::receive(&tx, host, &queue.region, &queue.name, max, timeout)?;
            tx.commit()?;
            rows
        };
        if !messages.is_empty() {
            return Ok(output::messages(messages, &q.message_names));
        }
        if q.wait == 0 || host.elapsed() > deadline {
            return Ok("{}".into());
        }
        let (tx, rx) = std::sync::mpsc::sync_channel(1);
        let wait = host.sleep(Duration::from_millis(100));
        host.spawn(Box::pin(async move {
            wait.await;
            let _ = tx.send(());
        }));
        rx.recv().map_err(|_| internal())?;
    }
}
