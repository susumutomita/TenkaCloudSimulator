//! SNS Query/XML with same-database queue delivery. No subscription initiates
//! a connection to the stored endpoint.
mod input;
pub mod policy;
pub mod store;

use crate::roles::xml::escape;
use base64::{
    Engine, alphabet,
    engine::general_purpose::{GeneralPurpose, NO_PAD, URL_SAFE_NO_PAD},
};
use http::{Request, Response};
use rusqlite::{Connection, Transaction};
use std::sync::atomic::{AtomicU64, Ordering};
use tenka_sim_core::{
    Host,
    policy::{ADMINISTRATOR, Decision, Identities},
};
use tenka_sim_rules::sns as rules;
#[derive(Debug)]
pub struct Error(pub &'static str, pub String);
type Result<T> = std::result::Result<T, Error>;
type Input = Request<Vec<u8>>;
const NS: &str = "http://sns.amazonaws.com/doc/2010-03-31/";
const XML: &str = "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n";
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        internal()
    }
}
fn internal() -> Error {
    Error(
        "InternalError",
        "Simulator SNS state operation failed.".into(),
    )
}
fn invalid(s: &str) -> Error {
    Error("InvalidParameterException", s.into())
}
fn denied(s: &str) -> Error {
    Error("AuthorizationErrorException", s.into())
}
fn missing() -> Error {
    Error(
        "NotFoundException",
        "Topic does not exist in this region.".into(),
    )
}
fn validation(s: &str) -> Error {
    Error("ValidationError", s.into())
}
fn field<'a>(r: &'a Input, k: &str) -> &'a str {
    r.headers()
        .get(k)
        .map_or("", |h| h.to_str().unwrap_or("\u{fffd}"))
}
/// Publish a message of another service of this process on a Standard topic
/// whose policy lets that service publish. It returns the message ID or why
/// nothing was published. Whoever subscribed a queue could send to it, which
/// authorizes the fanout.
pub fn announce(
    tx: &Transaction<'_>,
    host: &dyn Host,
    service: &str,
    topic: &str,
    message: &str,
) -> Result<std::result::Result<String, String>> {
    let publish = || {
        if !policy::grant(tx, topic, service)?.1 {
            return Ok(Err(format!(
                "The topic policy does not allow {service} to publish (SNS:Publish)."
            )));
        }
        let topic = store::get_topic(tx, topic)?;
        store::publish_queues(tx, host, &topic, message, "", &mut |_| Ok(())).map(Ok)
    };
    publish().or_else(|error| match error {
        error if error.0 == "InternalError" => Err(error),
        Error(code, message) => Ok(Err(format!("{code}: {message}"))),
    })
}
pub fn matches(r: &Input) -> bool {
    rules::selected(field(r, "x-simulator-service"), field(r, "authorization"))
}
pub fn capabilities() -> serde_json::Value {
    serde_json::from_str(include_str!("capabilities.json")).expect("SNS capabilities")
}
fn attributes(entries: &[(&str, &str)]) -> String {
    let mut text = String::from("<Attributes>");
    for (k, v) in entries {
        text.push_str(&format!(
            "<entry><key>{k}</key><value>{}</value></entry>",
            escape(v)
        ))
    }
    text.push_str("</Attributes>");
    text
}
fn page<T>(
    items: &[T],
    scope: &str,
    token: &str,
    arn: impl Fn(&T) -> &str,
    tag: &str,
    member: impl Fn(&T) -> String,
) -> Result<String> {
    let mut start = 0;
    if !token.is_empty() {
        let bad = || invalid("Invalid NextToken for this request.");
        if token.len() > 2048 {
            return Err(bad());
        }
        let bytes = GeneralPurpose::new(
            &alphabet::URL_SAFE,
            NO_PAD.with_decode_allow_trailing_bits(true),
        )
        .decode(
            token
                .strip_prefix("SNS1.")
                .ok_or_else(bad)?
                .replace(['\n', '\r'], ""),
        )
        .map_err(|_| bad())?;
        let text = std::str::from_utf8(&bytes).map_err(|_| bad())?;
        let (_, cursor) = text
            .split_once('\0')
            .filter(|(s, c)| *s == scope && !c.is_empty() && rules::valid_text(c))
            .ok_or_else(bad)?;
        start = items.partition_point(|item| arn(item) <= cursor);
    }
    let end = (start + 100).min(items.len());
    let mut out = format!("<{tag}>");
    for item in &items[start..end] {
        out.push_str(&format!("<member>{}</member>", member(item)))
    }
    out.push_str(&format!("</{tag}>"));
    if end < items.len() {
        let next = URL_SAFE_NO_PAD.encode(format!("{scope}\0{}", arn(&items[end - 1])));
        out.push_str(&format!("<NextToken>SNS1.{next}</NextToken>"));
    }
    Ok(out)
}
fn topic_region(arn: &str, region: &str) -> Result<()> {
    let r =
        rules::region(arn).ok_or_else(|| invalid("TopicArn must be a simulator SNS topic ARN."))?;
    if r != region {
        return Err(missing());
    }
    Ok(())
}
fn perform(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    q: &input::Form,
    mut authorize: impl FnMut(&str, bool) -> Result<()>,
) -> Result<Option<String>> {
    let op = q.value("Action");
    let arn = q.value("TopicArn");
    let sub = q.value("SubscriptionArn");
    let token = q.value("NextToken");
    let lookup = |a: &str| -> Result<store::Topic> {
        let topic = store::get_topic(tx, a)?;
        if topic.region != region {
            return Err(missing());
        }
        Ok(topic)
    };
    Ok(Some(match op {
        "CreateTopic" => {
            let name = q.value("Name");
            let (display, fifo) = q.attributes()?;
            if !rules::topic(name, fifo) {
                return Err(invalid(
                    "Topic names are 1-256 alphanumeric, hyphen or underscore characters; FIFO topic names must end in .fifo.",
                ));
            }
            authorize(&store::arn(region, name), false)?;
            let (t, _) = store::create_topic(tx, host, region, name, &display, fifo)?;
            format!("<TopicArn>{}</TopicArn>", escape(&t.arn))
        }
        "ListTopics" => {
            authorize("*", false)?;
            page(
                &store::list_topics(tx, region)?,
                &format!("{op}:{region}"),
                token,
                |t| &t.arn,
                "Topics",
                |t| format!("<TopicArn>{}</TopicArn>", escape(&t.arn)),
            )?
        }
        "DeleteTopic" => {
            topic_region(arn, region)?;
            authorize(arn, false)?;
            store::delete_topic(tx, arn)?;
            return Ok(None);
        }
        "GetTopicAttributes" => {
            authorize(arn, false)?;
            policy::attributes(tx, arn, region)?
        }
        "SetTopicAttributes" => {
            authorize(arn, false)?;
            topic_region(arn, region)?;
            if q.value("AttributeName") != "Policy" {
                return Err(invalid(
                    "Only the notification service Policy attribute is supported.",
                ));
            }
            policy::set(
                tx,
                arn,
                if q.valid("AttributeValue") {
                    q.value("AttributeValue")
                } else {
                    ""
                },
            )?;
            return Ok(None);
        }
        "Subscribe" => {
            q.subscription()?;
            let topic = lookup(arn)?;
            let protocol = q.value("Protocol").to_lowercase();
            let endpoint = q.endpoint(&protocol, region)?;
            authorize(arn, false)?;
            let s = if protocol == "sqs" {
                authorize(endpoint, true)?;
                store::subscribe_queue(tx, host, &topic, endpoint)?
            } else {
                store::subscribe(tx, host, &topic, &protocol, endpoint)?
            };
            format!("<SubscriptionArn>{}</SubscriptionArn>", escape(&s.arn))
        }
        "GetSubscriptionAttributes" => {
            let (topic, r) = rules::subscription(sub).ok_or_else(|| {
                invalid("SubscriptionArn must be a simulator SNS subscription ARN.")
            })?;
            if r != region {
                return Err(Error(
                    "NotFoundException",
                    "Subscription does not exist in this region.".into(),
                ));
            }
            authorize(topic, false)?;
            let s = store::retained_subscription(tx, sub, topic, region)?;
            attributes(&[
                ("SubscriptionArn", &s.arn),
                ("TopicArn", &s.topic_arn),
                ("Owner", "000000000000"),
                ("Protocol", &s.protocol),
                ("Endpoint", &s.endpoint),
                ("ConfirmationWasAuthenticated", "false"),
                ("PendingConfirmation", "false"),
                ("RawMessageDelivery", "false"),
            ])
        }
        "Unsubscribe" => {
            let s = store::get_subscription(tx, sub)?;
            lookup(&s.topic_arn)?;
            authorize(&s.topic_arn, false)?;
            store::unsubscribe(tx, sub)?;
            return Ok(None);
        }
        "ListSubscriptions" | "ListSubscriptionsByTopic" => {
            let subs = if op == "ListSubscriptions" {
                authorize("*", false)?;
                store::list_subscriptions(tx, region)?
            } else {
                lookup(arn)?;
                authorize(arn, false)?;
                store::list_subscriptions_by_topic(tx, arn)?
            };
            page(
                &subs,
                &format!("{op}:{region}:{arn}"),
                token,
                |s| &s.arn,
                "Subscriptions",
                |s| {
                    format!(
                        "<SubscriptionArn>{}</SubscriptionArn><TopicArn>{}</TopicArn><Protocol>{}</Protocol><Endpoint>{}</Endpoint><Owner>000000000000</Owner>",
                        escape(&s.arn),
                        escape(&s.topic_arn),
                        escape(&s.protocol),
                        escape(&s.endpoint)
                    )
                },
            )?
        }
        "Publish" => {
            let topic = lookup(arn)?;
            let message = q.value("Message");
            let subject = q.value("Subject");
            if message.is_empty() || message.len() > 262144 || !q.valid("Message") {
                return Err(invalid(
                    "Message is required and limited to 256 KiB of UTF-8.",
                ));
            }
            if !rules::subject(subject) || !q.valid("Subject") {
                return Err(invalid(
                    "Subject must be UTF-8 text with fewer than 100 characters and no line breaks or control characters.",
                ));
            }
            authorize(arn, false)?;
            if topic.fifo {
                return Err(invalid(
                    "FIFO publication, ordering and deduplication are unsupported; no message was recorded.",
                ));
            }
            let id = store::publish_queues(tx, host, &topic, message, subject, &mut |a| {
                authorize(a, true)
            })?;
            format!("<MessageId>{id}</MessageId>")
        }
        _ => return Err(internal()),
    }))
}
pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    principal: &str,
    r: &Input,
    sequence: &AtomicU64,
) -> Response<Vec<u8>> {
    let mut decision = None;
    let result = input::parse(r).and_then(|(region, q)| {
        let snapshot = Identities::snapshot_in(
            db,
            if principal.is_empty() {
                ADMINISTRATOR
            } else {
                principal
            },
        )
        .map_err(|_| internal())?;
        let op = q.value("Action");
        let action = format!("sns:{op}");
        let tx = db.transaction()?;
        let payload = perform(&tx, host, region, &q, |arn, queue| {
            let d = snapshot.decision(if queue { "sqs:SendMessage" } else { &action }, arn);
            if !queue || d != Decision::Allowed {
                decision = Some(d.as_str())
            }
            if d == Decision::Allowed {
                return Ok(());
            }
            let prefix = if queue {
                "Local SQS fanout requires sqs:SendMessage on every destination: "
            } else {
                "IAM evaluation: "
            };
            Err(denied(&format!("{prefix}{}", d.as_str())))
        })?;
        tx.commit()?;
        Ok((op.to_owned(), payload))
    });
    let id = format!(
        "sns-local-{:016x}",
        sequence.fetch_add(1, Ordering::Relaxed).wrapping_add(1)
    );
    let mut builder = Response::builder();
    if let Some(d) = decision {
        builder = builder.header("x-simulator-iam-decision", d)
    }
    let text = match result {
        Ok((op, payload)) => {
            builder = builder.header("content-type", "text/xml");
            let inner =
                payload.map_or_else(String::new, |s| format!("<{op}Result>{s}</{op}Result>"));
            format!(
                "{XML}<{op}Response xmlns=\"{NS}\">{inner}<ResponseMetadata><RequestId>{id}</RequestId></ResponseMetadata></{op}Response>"
            )
        }
        Err(Error(code, message)) => {
            let (status, code) = match code {
                "InvalidParameterException" => (400, "InvalidParameter"),
                "NotFoundException" => (404, "NotFound"),
                "AuthorizationErrorException" => (403, "AuthorizationError"),
                "LimitExceededException" => (409, code),
                "RequestEntityTooLarge" => (413, code),
                "InternalError" => (500, code),
                _ => (400, code),
            };
            if status == 413 && r.version() == http::Version::HTTP_11 {
                builder = builder.header("connection", "close")
            }
            builder = builder
                .status(status)
                .header("content-type", "application/xml");
            let kind = if status >= 500 { "Receiver" } else { "Sender" };
            let clean: String = message
                .chars()
                .map(|c| {
                    if c < ' ' && !matches!(c, '\t' | '\r' | '\n')
                        || matches!(c, '\u{fffe}' | '\u{ffff}')
                    {
                        '\u{fffd}'
                    } else {
                        c
                    }
                })
                .collect();
            format!(
                "{XML}<ErrorResponse xmlns=\"{NS}\"><Error><Type>{kind}</Type><Code>{code}</Code><Message>{}</Message></Error><RequestId>{id}</RequestId></ErrorResponse>",
                escape(&clean)
            )
        }
    };
    builder.body(text.into_bytes()).expect("static SNS headers")
}
