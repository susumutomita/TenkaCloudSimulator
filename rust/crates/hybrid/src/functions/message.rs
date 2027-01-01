//! What the layer of a function and Tenka say to each other, and who may read it.
//! Nothing here sends or stores anything.
use crate::{Reply, form, ports::Principal};
use base64::{Engine, engine::general_purpose::STANDARD};
use http::{HeaderName, HeaderValue, StatusCode};
use percent_encoding::percent_decode_str;
use serde::{Deserialize, Deserializer, Serialize};
use serde_json::{Value, json};
use std::{fmt::Write, time::Duration};
use time::OffsetDateTime;

/// The name of the queue and the first part of every other name.
pub const NAME: &str = "tenka-egress";
/// The list of the hosts that the layer hands to Tenka.
pub const HOSTS: &str = "hosts.json";
/// Stands in the list for the services whose refusals the layer hands over.
pub const JUDGED: &str = "?";

/// What the layer sends. The body is in the bucket if it is too large for a message.
#[derive(Clone, Debug, Default, Deserialize)]
#[serde(default)]
pub struct Request {
    pub id: String,
    pub environment: String,
    pub method: String,
    pub url: String,
    #[serde(deserialize_with = "stated")]
    pub headers: Vec<(String, String)>,
    #[serde(deserialize_with = "bytes")]
    pub body: Vec<u8>,
    pub stored: bool,
    /// For a request that the emulator refused.
    pub refusal: Option<Refusal>,
    /// The region and the service for which the function signed it.
    pub scope: String,
}

/// An answer of the emulator that a function got.
#[derive(Clone, Debug, Default, Deserialize)]
#[serde(default)]
pub struct Refusal {
    pub status: u16,
    /// The error code, if a header has it.
    #[serde(rename = "type")]
    pub kind: String,
    #[serde(deserialize_with = "bytes")]
    pub body: Vec<u8>,
}

fn stated<'d, D: Deserializer<'d>, T: Deserialize<'d> + Default>(from: D) -> Result<T, D::Error> {
    Ok(Option::deserialize(from)?.unwrap_or_default())
}

fn bytes<'d, D: Deserializer<'d>>(from: D) -> Result<Vec<u8>, D::Error> {
    let text: String = stated(from)?;
    STANDARD.decode(text).map_err(serde::de::Error::custom)
}

/// The form that the Lambda runtime expects from its host.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize)]
pub struct Answer {
    pub id: String,
    #[serde(skip_serializing_if = "is_zero")]
    pub status: u16,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub reason: String,
    pub headers: Option<Vec<(String, String)>>,
    #[serde(serialize_with = "text")]
    pub body: Option<Vec<u8>>,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub stored: bool,
    #[serde(skip_serializing_if = "str::is_empty")]
    pub refused: std::borrow::Cow<'static, str>,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub detail: String,
}

fn is_zero(status: &u16) -> bool {
    *status == 0
}

fn text<S: serde::Serializer>(body: &Option<Vec<u8>>, to: S) -> Result<S::Ok, S::Error> {
    body.as_ref()
        .map(|body| STANDARD.encode(body))
        .serialize(to)
}

impl Answer {
    pub fn unknown() -> Self {
        Self {
            refused: "unknown_service".into(),
            ..Self::default()
        }
    }

    pub fn refused(kind: &'static str, detail: std::fmt::Arguments<'_>) -> Self {
        Self {
            refused: kind.into(),
            detail: format!("TenkaCloud Simulator: {detail}"),
            ..Self::default()
        }
    }

    pub fn failed(detail: std::fmt::Arguments<'_>) -> Self {
        Self::refused("failed", detail)
    }

    /// The answer of a host or a service, without what describes its connection.
    pub fn of(reply: Reply) -> Self {
        let (head, body) = reply.into_parts();
        let mut headers = head
            .headers
            .iter()
            .filter(|(name, _)| !crate::emulator::CONNECTION_HEADERS.contains(&name.as_str()))
            .map(|(name, value)| {
                let value = String::from_utf8_lossy(value.as_bytes());
                (name.to_string(), value.into_owned())
            })
            .collect::<Vec<_>>();
        headers.sort_by(|(one, _), (other, _)| one.cmp(other));
        Self {
            status: head.status.as_u16(),
            reason: reason(head.status),
            headers: Some(headers),
            body: Some(body),
            ..Self::default()
        }
    }
}

/// The text of a status as net/http has it.
fn reason(status: StatusCode) -> String {
    match status.as_u16() {
        203 => "Non-Authoritative Information",
        413 => "Request Entity Too Large",
        414 => "Request URI Too Long",
        416 => "Requested Range Not Satisfiable",
        _ => status.canonical_reason().unwrap_or_default(),
    }
    .into()
}

/// The parts of the URL of a request.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Target {
    pub host: String,
    /// As it goes into the request.
    path: String,
}

impl Target {
    /// Nothing for a URL that is not one of an HTTPS service at its usual port.
    pub fn parse(url: &str) -> Option<Self> {
        if url.bytes().any(|byte| byte < b' ' || byte == 0x7f) {
            return None;
        }
        let url = url.split_once('#').map_or(url, |(url, _)| url);
        let (scheme, rest) = url.split_once("://")?;
        let end = rest.find(['/', '?']).unwrap_or(rest.len());
        let (authority, rest) = rest.split_at(end);
        let (host, port) = authority.split_once(':').unwrap_or((authority, ""));
        if !scheme.eq_ignore_ascii_case("https") || !matches!(port, "" | "443") || host.is_empty() {
            return None;
        }
        // A name with an account, brackets or escapes is not one that has a host.
        if host
            .bytes()
            .any(|byte| !byte.is_ascii_alphanumeric() && !matches!(byte, b'.' | b'-' | b'_'))
        {
            return None;
        }
        let (path, query) = match rest.split_once('?') {
            Some((path, query)) => (path, Some(query)),
            None => (rest, None),
        };
        let mut path = escaped(path)?;
        if path.is_empty() {
            path.push('/');
        }
        if let Some(query) = query {
            path.push('?');
            path.push_str(query);
        }
        Some(Self {
            host: host.into(),
            path,
        })
    }

    /// The same resource at another address.
    pub fn at(&self, address: &str) -> Option<http::Uri> {
        format!("https://{address}{}", self.path).parse().ok()
    }

    /// The path without the query.
    pub fn path(&self) -> &str {
        self.path.split('?').next().unwrap_or_default()
    }
}

/// A path as it was written. If it has a character that needs an escape, all are
/// escaped as net/url does. Nothing if an escape is wrong.
fn escaped(path: &str) -> Option<String> {
    form::unescape(path).or_else(|| {
        // It can hold an escape of a byte that is no text.
        let wrong = |rest: &str| {
            let pair = rest.as_bytes().get(..2);
            !pair.is_some_and(|pair| pair.iter().all(u8::is_ascii_hexdigit))
        };
        (!path.split('%').skip(1).any(wrong)).then(String::new)
    })?;
    let plain = |byte: u8| byte.is_ascii_alphanumeric() || b"-_.~$&+,/:;=@".contains(&byte);
    if path
        .bytes()
        .all(|byte| plain(byte) || b"!'()*[]%".contains(&byte))
    {
        return Some(path.into());
    }
    let mut text = String::new();
    for byte in percent_decode_str(path) {
        if plain(byte) {
            text.push(byte.into());
        } else {
            let _ = write!(text, "%{byte:02X}");
        }
    }
    Some(text)
}

/// The spelling of a header in the messages: `Content-Type`.
fn title(name: &str) -> String {
    let parts = name.split('-').map(|part| {
        let (first, rest) = part.split_at(part.len().min(1));
        first.to_ascii_uppercase() + rest
    });
    parts.collect::<Vec<_>>().join("-")
}

/// The headers of a function that go to a host. The address and the body decide about
/// the others.
pub fn outbound(headers: &[(String, String)]) -> Result<http::HeaderMap, String> {
    let mut sent = http::HeaderMap::new();
    for (name, value) in headers {
        let lower = name.to_ascii_lowercase();
        if crate::emulator::CONNECTION_HEADERS.contains(&lower.as_str())
            || matches!(lower.as_str(), "content-length" | "host")
        {
            continue;
        }
        let field = HeaderName::from_bytes(lower.as_bytes())
            .map_err(|_| format!("net/http: invalid header field name {name:?}"))?;
        let value =
            HeaderValue::from_bytes(value.trim_matches([' ', '\t']).as_bytes()).map_err(|_| {
                let shown = title(&lower);
                format!("net/http: invalid header field value for {shown:?}")
            })?;
        if field == http::header::USER_AGENT {
            sent.insert(field, value);
        } else {
            sent.append(field, value);
        }
    }
    Ok(sent)
}

fn document(statements: Value) -> String {
    json!({"Version": "2012-10-17", "Statement": statements}).to_string()
}

/// The identities of one start.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Place {
    pub account: String,
    /// The ARN that the emulator gives to this simulator.
    pub operator: String,
}

impl Place {
    /// The path of the bucket of a region.
    pub fn bucket(&self, region: &str) -> String {
        format!("/{NAME}-{}-{region}", self.account)
    }

    /// Everyone except this simulator.
    fn others(&self) -> Value {
        json!({"ArnNotEquals": {"aws:PrincipalArn": self.operator}})
    }

    /// Lets a session write its requests, read its responses and send messages. The
    /// denials also bind roles that may use every bucket and queue.
    pub fn policies(&self, region: &str) -> (String, String) {
        let arn = format!("arn:aws:s3:::{}/", &self.bucket(region)[1..]);
        let requests = format!("{arn}${{aws:userid}}/*/request");
        let responses = format!("{arn}${{aws:userid}}/*/response");
        let hosts = format!("{arn}{HOSTS}");
        let queue = format!("arn:aws:sqs:{region}:{}:{NAME}", self.account);
        let local = json!({"StringEquals": {"aws:PrincipalAccount": self.account}});
        let readable = json!([responses, hosts]);
        let others = self.others();
        (
            document(json!([
                {"Effect": "Allow", "Principal": "*", "Action": "s3:PutObject", "Resource": requests, "Condition": local},
                {"Effect": "Allow", "Principal": "*", "Action": "s3:GetObject", "Resource": readable, "Condition": local},
                {"Effect": "Deny", "Principal": "*", "Action": "s3:*", "NotResource": [requests, responses, hosts], "Condition": others},
                {"Effect": "Deny", "Principal": "*", "NotAction": "s3:PutObject", "Resource": requests, "Condition": others},
                {"Effect": "Deny", "Principal": "*", "NotAction": "s3:GetObject", "Resource": readable, "Condition": others},
            ])),
            document(json!([
                {"Effect": "Allow", "Principal": "*", "Action": "sqs:SendMessage", "Resource": queue, "Condition": local},
                {"Effect": "Deny", "Principal": "*", "NotAction": "sqs:SendMessage", "Resource": queue, "Condition": others},
            ])),
        )
    }

    /// Lets only one session read the queue of its environment.
    pub fn replies(&self, region: &str, account: &str, name: &str, caller: &str) -> String {
        let arn = format!("arn:aws:sqs:{region}:{account}:{name}");
        document(json!([
            {"Effect": "Allow", "Principal": {"AWS": caller}, "Action": "sqs:ReceiveMessage", "Resource": arn},
            {"Effect": "Deny", "NotPrincipal": {"AWS": [caller, self.operator]}, "Action": "sqs:*", "Resource": arn},
            {"Effect": "Deny", "Principal": "*", "NotAction": "sqs:ReceiveMessage", "Resource": arn, "Condition": self.others()},
        ]))
    }
}

/// The ARN of the session of a role.
pub fn session_arn(caller: &Principal) -> String {
    let role = caller.arn.rsplit('/').next().unwrap_or_default();
    format!(
        "arn:aws:sts::{}:assumed-role/{role}/{}",
        account_of(caller),
        caller.session
    )
}

/// The account in the ARN of a role.
pub fn account_of(caller: &Principal) -> &str {
    caller.arn.split(':').nth(4).unwrap_or_default()
}

/// A message of a queue with the times of the emulator.
#[derive(Clone, Debug, Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub struct Queued {
    pub body: String,
    pub receipt_handle: String,
    pub attributes: Attributes,
}

#[derive(Clone, Debug, Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub struct Attributes {
    pub sender_id: String,
    sent_timestamp: String,
    approximate_first_receive_timestamp: String,
}

fn milliseconds(text: &str) -> i64 {
    text.parse().unwrap_or_default()
}

impl Queued {
    pub fn sent(&self) -> OffsetDateTime {
        let sent = milliseconds(&self.attributes.sent_timestamp);
        OffsetDateTime::UNIX_EPOCH
            .checked_add(time::Duration::milliseconds(sent))
            .unwrap_or(OffsetDateTime::UNIX_EPOCH)
    }

    /// How long the message was in the queue. Both ends of it are times of the
    /// emulator, whose clock can differ from the one of this process. If it does not
    /// tell when somebody first received the message, this is zero.
    pub fn waited(&self) -> Duration {
        let received = milliseconds(&self.attributes.approximate_first_receive_timestamp);
        let waited = received.saturating_sub(milliseconds(&self.attributes.sent_timestamp));
        Duration::from_millis(waited.try_into().unwrap_or_default())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn only_the_url_of_a_plain_https_service_has_a_target() {
        for (url, sent) in [
            ("https://a.example/a%2Fb/../c?q=%20x", "/a%2Fb/../c?q=%20x"),
            ("https://a.example:443", "/"),
            ("HTTPS://a.example?x#y", "/?x"),
            ("https://a.example/%ff", "/%ff"),
            ("https://a.example/a b%2F\"", "/a%20b/%22"),
        ] {
            let target = Target::parse(url).unwrap();
            let uri = target.at("127.0.0.1:1").unwrap();
            assert_eq!(target.host, "a.example");
            assert_eq!(uri.path_and_query().unwrap().as_str(), sent, "{url}");
        }
        for url in [
            "https://a.example:8443/",
            "http://a.example/",
            "https://u:p@a.example/",
            "https://%zz/",
            "https://a.example/%zz",
            "https://127.0.0.1:9/",
            "https:///x",
            "a.example",
            "https://a.example/\n",
        ] {
            assert_eq!(Target::parse(url), None, "{url}");
        }
    }

    #[test]
    fn a_message_keeps_its_form() {
        let request: Request = serde_json::from_str(
            r#"{"id":"1","headers":[["A","1"],["a","2"],["Host","h"],["User-Agent","x"],["Upgrade","u"]],"body":"aGk=","refusal":{"status":400,"type":"","body":null},"more":1}"#,
        )
        .unwrap();
        assert_eq!(
            (request.body.as_slice(), request.stored),
            (&b"hi"[..], false)
        );
        let sent = outbound(&request.headers).unwrap();
        assert_eq!((sent.len(), sent.get_all("a").iter().count()), (3, 2));
        assert!(outbound(&[("a b".into(), "1".into())]).is_err());
        let mut reply = Reply::new(b"x".to_vec());
        for (name, value) in [
            ("set-cookie", "a"),
            ("connection", "close"),
            ("set-cookie", "b"),
        ] {
            reply.headers_mut().append(name, value.parse().unwrap());
        }
        *reply.status_mut() = StatusCode::PAYLOAD_TOO_LARGE;
        assert_eq!(
            json!(Answer::of(reply)).to_string(),
            r#"{"body":"eA==","headers":[["set-cookie","a"],["set-cookie","b"]],"id":"","reason":"Request Entity Too Large","status":413}"#
        );
        assert_eq!(
            json!(Answer::unknown()).to_string(),
            r#"{"body":null,"headers":null,"id":"","refused":"unknown_service"}"#
        );
    }

    #[test]
    fn the_wait_of_a_message_needs_both_times() {
        let message = |text| serde_json::from_str::<Queued>(text).unwrap();
        let sent = r#"{"Attributes":{"SentTimestamp":"1766500000000"}}"#;
        assert_eq!(message(sent).waited(), Duration::ZERO);
        let both = r#"{"Attributes":{"SentTimestamp":"1766500000000","ApproximateFirstReceiveTimestamp":"1766500001500"}}"#;
        assert_eq!(message(both).waited(), Duration::from_millis(1500));
    }
}
