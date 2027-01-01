//! What the worker of a running build may call in the emulator: single items of
//! DynamoDB and whole objects of S3. The role of the build must allow each call, and
//! no option of a request can show more than the role may read.
use super::{Delegated, documents::unique, roles::Role};
use crate::{emulator::Call, sign::header};
use base64::{Engine, engine::general_purpose::STANDARD};
use http::{Method, StatusCode};
use serde_json::{Map, Value};
use std::time::Duration;
use tenka_sim_rules::aws::{
    ACCOUNT, codebuild::source::WORKER, codepipeline::object_key, s3::valid_name,
};
use tenka_sim_wire::local::content_type;

/// The time for one call, which the build waits for.
const WAIT: Duration = Duration::from_millis(1500);
/// The largest answer about an item.
const ITEM: usize = 512 << 10;

/// An HTTP status and a body.
pub type Answer = (u16, Vec<u8>);

fn said(status: u16, body: &str) -> Answer {
    (status, body.as_bytes().to_vec())
}

/// The table of a request without options that the worker may not use, or nothing.
fn table(data: &[u8], action: &str) -> Option<String> {
    let request = unique(std::str::from_utf8(data).ok()?)?;
    if holds_null(&request) {
        return None;
    }
    let fields = request.as_object()?;
    let filled = |name: &str| {
        let member = fields.get(name).and_then(Value::as_object);
        member.is_some_and(|member: &Map<_, _>| !member.is_empty())
    };
    let only = |names: &[&str]| fields.keys().all(|name| names.contains(&name.as_str()));
    let usable = match action {
        "GetItem" => {
            filled("Key")
                && only(&["TableName", "Key", "ConsistentRead"])
                && fields.get("ConsistentRead").is_none_or(Value::is_boolean)
        }
        // The owner evaluates the condition together with the write. An option that
        // returns the earlier item would show it to a role that may only write.
        "PutItem" => {
            filled("Item")
                && only(&[
                    "TableName",
                    "Item",
                    "ConditionExpression",
                    "ExpressionAttributeNames",
                    "ExpressionAttributeValues",
                ])
                && fields
                    .get("ConditionExpression")
                    .is_none_or(Value::is_string)
        }
        _ => false,
    };
    let name = fields.get("TableName")?.as_str()?;
    let named = (3..=255).contains(&name.len())
        && name
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"_.-".contains(&b));
    (usable && named).then(|| name.to_owned())
}

/// The value NULL of DynamoDB is {"NULL":true}, never null.
fn holds_null(value: &Value) -> bool {
    match value {
        Value::Null => true,
        Value::Array(items) => items.iter().any(holds_null),
        Value::Object(members) => members.values().any(holds_null),
        _ => false,
    }
}

/// The checksum that the AWS CLI sends with an object: CRC-64/NVME in base64.
fn digest(data: &[u8]) -> String {
    const TABLE: [u64; 256] = {
        let mut table = [0; 256];
        let mut at = 0;
        while at < 256 {
            let mut sum = at as u64;
            let mut bit = 0;
            while bit < 8 {
                sum = (sum >> 1)
                    ^ if sum & 1 == 1 {
                        0x9a6c_9329_ac4b_c9b5
                    } else {
                        0
                    };
                bit += 1;
            }
            table[at] = sum;
            at += 1;
        }
        table
    };
    let sum = data.iter().fold(!0, |sum: u64, byte| {
        TABLE[usize::from((sum as u8) ^ byte)] ^ (sum >> 8)
    });
    STANDARD.encode((!sum).to_be_bytes())
}

fn plain_header(value: &str) -> bool {
    (1..=512).contains(&value.len()) && value.bytes().all(|b| (b' '..=b'~').contains(&b))
}

fn media(value: &str) -> bool {
    plain_header(value)
        && content_type(value).is_some_and(|(kind, _)| {
            !kind.contains('*')
                && kind
                    .split_once('/')
                    .is_some_and(|(kind, sub)| !kind.is_empty() && !sub.is_empty())
        })
}

/// One object that a build asks for. Its path needs no escape in a URL.
struct Wanted<'a> {
    path: &'a str,
    action: &'static str,
    method: Method,
    /// The type of a new object and its content.
    content: Option<(&'a str, &'a [u8])>,
}

const DENIED: &str = "<Error><Code>AccessDenied</Code></Error>";
const FAILED: &str = "<Error><Code>InternalError</Code></Error>";

impl<'a> Wanted<'a> {
    fn read(target: &str, data: &'a [u8]) -> Result<Self, Answer> {
        let denied = || said(403, DENIED);
        let line = |data: &'a [u8]| {
            let end = data.iter().position(|byte| *byte == b'\n')?;
            Some((std::str::from_utf8(&data[..end]).ok()?, &data[end + 1..]))
        };
        let (path, rest) = line(data).ok_or_else(denied)?;
        let (bucket, key) = path.split_once('/').ok_or_else(denied)?;
        let segment = |part: &str| {
            !matches!(part, "" | "." | "..")
                && part
                    .bytes()
                    .all(|b| b.is_ascii_alphanumeric() || b"._-".contains(&b))
        };
        if !valid_name(bucket) || !object_key(key) || !key.split('/').all(segment) {
            return Err(denied());
        }
        let (action, method) = match target {
            "S3.GetObject" => ("s3:GetObject", Method::GET),
            "S3.HeadObject" => ("s3:GetObject", Method::HEAD),
            "S3.PutObject" => ("s3:PutObject", Method::PUT),
            _ => return Err(denied()),
        };
        let content = if method == Method::PUT {
            Some(line(rest).ok_or_else(denied)?)
        } else if rest.is_empty() {
            None
        } else {
            return Err(denied());
        };
        Ok(Self {
            path,
            action,
            method,
            content,
        })
    }

    /// The type of a new object, after its bytes were compared with their checksum.
    fn checked(&self) -> Result<Option<(&'a str, &'a [u8])>, Answer> {
        let Some((head, body)) = self.content else {
            return Ok(None);
        };
        let (kind, sum) = head
            .split_once('\t')
            .map_or((head, None), |(kind, sum)| (kind, Some(sum)));
        if body.len() > WORKER.archive || !media(kind) {
            return Err(said(403, DENIED));
        }
        if sum.is_some_and(|sum| sum != digest(body)) {
            return Err(said(400, "<Error><Code>BadDigest</Code></Error>"));
        }
        Ok(Some((kind, body)))
    }
}

impl Delegated {
    /// Reads or writes one item. `action` is GetItem or PutItem.
    pub fn item(&self, region: &str, role: &Role, action: &str, data: Vec<u8>) -> Answer {
        let Some(table) = table(&data, action) else {
            return said(
                400,
                r#"{"__type":"ValidationException","message":"Unsupported build item request."}"#,
            );
        };
        let resource = format!("arn:aws:dynamodb:{region}:{ACCOUNT}:table/{table}");
        if !role.allows(&format!("dynamodb:{action}"), &resource) {
            return said(
                403,
                r#"{"__type":"AccessDeniedException","message":"Build role cannot access this item."}"#,
            );
        }
        let target = format!("DynamoDB_20120810.{action}");
        match self.json(&self.ctx(WAIT), region, "dynamodb", &target, data) {
            Ok((body, status @ (200 | 400 | 403)))
                if body.len() <= ITEM && serde_json::from_slice::<Value>(&body).is_ok() =>
            {
                (status, body)
            }
            _ => said(
                502,
                r#"{"__type":"InternalServerError","message":"Local DynamoDB operation unavailable."}"#,
            ),
        }
    }

    /// Reads, describes or writes one object. A zero byte begins every success, so that
    /// an empty object is an answer, too.
    pub fn object_of(&self, region: &str, role: &Role, target: &str, data: &[u8]) -> Answer {
        self.exchange(region, role, target, data)
            .unwrap_or_else(|refused| refused)
    }

    fn exchange(
        &self,
        region: &str,
        role: &Role,
        target: &str,
        data: &[u8],
    ) -> Result<Answer, Answer> {
        let wanted = Wanted::read(target, data)?;
        if !role.allows(wanted.action, &format!("arn:aws:s3:::{}", wanted.path)) {
            return Err(said(403, DENIED));
        }
        let failed = || said(502, FAILED);
        let path = format!("/{}", wanted.path);
        let mut call = Call::new(region, "s3", wanted.method.clone(), &path);
        if let Some((kind, body)) = wanted.checked()? {
            call = call.header("content-type", kind).body(body);
        }
        let signer = self.emulator.operator();
        let reply = self.emulator.call_as(&self.ctx(WAIT), signer, call);
        let (head, body) = reply.map_err(|_| failed())?.into_parts();
        let home = header(&head.headers, "x-amz-bucket-region");
        if !home.is_empty() && home != region {
            return Err(said(403, DENIED));
        }
        if head.status == StatusCode::NOT_FOUND && wanted.method != Method::PUT {
            return Err(said(404, "<Error><Code>NoSuchKey</Code></Error>"));
        }
        if head.status != StatusCode::OK {
            return Err(failed());
        }
        let mut answer = vec![0];
        if wanted.method != Method::HEAD {
            answer.extend(body);
            return Ok((200, answer));
        }
        // Only what a download in one part needs.
        let size = header(&head.headers, "content-length").parse::<usize>();
        let size = size.ok().filter(|size| *size <= WORKER.archive);
        let size = size.ok_or_else(|| said(400, "<Error><Code>InvalidRequest</Code></Error>"))?;
        let mut about = Map::from_iter([("content-length".into(), size.to_string().into())]);
        for name in ["last-modified", "etag", "content-type"] {
            let value = header(&head.headers, name);
            if value.is_empty() {
                continue;
            }
            if !plain_header(value) {
                return Err(failed());
            }
            about.insert(name.into(), value.into());
        }
        answer.extend(Value::from(about).to_string().into_bytes());
        Ok((200, answer))
    }
}

#[test]
fn a_build_can_ask_only_for_what_its_role_can_be_asked_about() {
    let get = br#"{"TableName":"jobs","Key":{"id":{"S":"1"}}}"#;
    assert_eq!(table(get, "GetItem").as_deref(), Some("jobs"));
    for refused in [
        &br#"{"TableName":"jobs","Key":{}}"#[..],
        br#"{"TableName":"jobs","Key":{"id":null}}"#,
        br#"{"TableName":"jobs","Key":{"id":{"S":"1"}},"ProjectionExpression":"id"}"#,
        br#"{"TableName":"jobs","Key":{"id":{"S":"1"}},"Key":{"id":{"S":"2"}}}"#,
    ] {
        assert!(table(refused, "GetItem").is_none());
    }
    let put = br#"{"TableName":"jobs","Item":{"id":{"S":"1"}},"ReturnValues":"ALL_OLD"}"#;
    assert!(table(put, "PutItem").is_none());
    // The check value of the CRC catalogue.
    assert_eq!(
        digest(b"123456789"),
        STANDARD.encode(0xAE8B_1486_0A79_9888_u64.to_be_bytes())
    );
}

#[test]
fn an_object_of_a_build_has_a_plain_path_and_its_checksum() {
    let read = |target: &str, data: &[u8]| Wanted::read(target, data).map(|w| w.checked().is_ok());
    assert_eq!(read("S3.GetObject", b"source/app/a.zip\n").ok(), Some(true));
    for refused in [
        "source/../a\n",
        "source/a b\n",
        "So/a\n",
        "source/a\nmore",
        "source/a",
    ] {
        assert!(
            read("S3.GetObject", refused.as_bytes()).is_err(),
            "{refused}"
        );
    }
    let put = format!("source/a\ntext/plain\t{}\nhello", digest(b"hello"));
    assert_eq!(read("S3.PutObject", put.as_bytes()).ok(), Some(true));
    assert_eq!(
        read("S3.PutObject", b"source/a\ntext/plain\tAAAA\nhello").ok(),
        Some(false)
    );
    assert_eq!(
        read("S3.PutObject", b"source/a\ntext/*\nhello").ok(),
        Some(false)
    );
}
