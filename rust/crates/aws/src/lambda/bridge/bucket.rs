//! Native S3 listings and batch deletion. The nested SDK records have
//! declaration-order fields while the surrounding map has sorted keys.
use super::*;
use base64::{Engine, engine::general_purpose::STANDARD};
use roxmltree::{Document, Node};
use serde::Deserialize;
use sha2::{Digest, Sha256};
use tenka_sim_rules::buckets::{objects::valid, valid_name};

const LIST: &str =
    "ListObjectsV2 takes Bucket, Prefix, Delimiter, MaxKeys, ContinuationToken and StartAfter.";
const DELETE: &str =
    "DeleteObjects takes Bucket and Delete with Objects (Key, VersionId) and Quiet.";

fn text<'a>(root: Node<'a, '_>, name: &str) -> &'a str {
    root.children()
        .find(|n| n.has_tag_name(name))
        .and_then(|n| n.text())
        .unwrap_or_default()
}
fn document(r: &Native) -> Option<Document<'_>> {
    Document::parse(std::str::from_utf8(r.body()).ok()?).ok()
}

pub(super) fn error(r: &Native) -> Reply {
    let status = r.status().as_u16();
    if let Some(doc) = document(r) {
        let root = doc.root_element();
        let code = text(root, "Code");
        if !code.is_empty() {
            return failure(code, text(root, "Message"), status);
        }
    }
    failed(status)
}

#[derive(Default, Deserialize)]
#[serde(default, deny_unknown_fields, rename_all = "lowercase")]
struct Args {
    bucket: String,
    prefix: String,
    delimiter: String,
    continuationtoken: String,
    startafter: String,
    maxkeys: Option<i64>,
}
#[derive(Default, Deserialize)]
#[serde(default, deny_unknown_fields)]
struct Batch {
    bucket: String,
    delete: Delete,
}
#[derive(Default, Deserialize)]
#[serde(default, deny_unknown_fields)]
struct Delete {
    objects: Option<Vec<Option<Object>>>,
    quiet: Option<bool>,
}
#[derive(Default, Deserialize)]
#[serde(default, deny_unknown_fields)]
struct Object {
    key: Option<String>,
    versionid: Option<String>,
}

fn fold(v: Value) -> Value {
    match v {
        Value::Object(o) => Value::Object(
            o.into_iter()
                .map(|(k, v)| {
                    (
                        k.replace('ſ', "s").replace('K', "k").to_ascii_lowercase(),
                        fold(v),
                    )
                })
                .collect(),
        ),
        Value::Array(a) => Value::Array(a.into_iter().map(fold).collect()),
        v => v,
    }
}
pub(super) fn call(g: &mut Gateway<'_>, op: &str, fields: Vec<(String, &RawValue)>) -> Reply {
    let batch = op == "DeleteObjects";
    let wrong = || invalid(if batch { DELETE } else { LIST });
    let raw: BTreeMap<_, _> = fields.iter().map(|(k, v)| (k, *v)).collect();
    if raw.values().any(|v| v.get() == "null") {
        return invalid("null is not a value of a parameter.");
    }
    let mut args = json!({});
    for (k, v) in fields {
        let k = k.replace('ſ', "s").replace('K', "k").to_ascii_lowercase();
        // Go decodes the token -0 as integer zero when targeting *int.
        if !batch && k == "maxkeys" && v.get() == "-0" {
            args[k] = json!(0);
            continue;
        }
        let Ok(value) = serde_json::from_str(v.get()) else {
            return wrong();
        };
        args[k] = value;
    }
    if batch {
        let Ok(input) = serde_json::from_value::<Batch>(fold(args)) else {
            return wrong();
        };
        if !valid_name(&input.bucket) {
            return wrong();
        }
        delete(g, input)
    } else {
        let Ok(input) = serde_json::from_value::<Args>(fold(args)) else {
            return wrong();
        };
        if !valid_name(&input.bucket) {
            return wrong();
        }
        list(g, input)
    }
}
fn list(g: &mut Gateway<'_>, input: Args) -> Reply {
    let mut page = input.maxkeys.unwrap_or(200);
    if page > 1000 {
        return failure(
            "InvalidArgument",
            "max-keys must be between 0 and 1000.",
            400,
        );
    }
    page = page.min(200);
    let mut query = form_urlencoded::Serializer::new(String::new());
    query.append_pair("list-type", "2");
    for (key, value) in [
        ("prefix", input.prefix),
        ("delimiter", input.delimiter),
        ("continuation-token", input.continuationtoken),
        ("start-after", input.startafter),
    ] {
        if !value.is_empty() {
            query.append_pair(key, &value);
        }
    }
    let base = query.finish();
    loop {
        let path = format!("/{}?{base}&max-keys={page}", input.bucket);
        let req = g.request("GET", &path).body(Vec::new());
        let response = match g.s3(req) {
            Ok(r) => r,
            Err(e) => return e,
        };
        if response.body().len() <= CAPACITY || page <= 1 {
            if response.status().as_u16() >= 300 {
                return error(&response);
            }
            let bytes = listing(&response);
            if bytes.len() <= CAPACITY || page <= 1 {
                return bytes;
            }
        }
        page /= 2;
    }
}
#[derive(Serialize)]
#[serde(rename_all = "PascalCase")]
struct Listed<'a> {
    key: &'a str,
    last_modified: &'a str,
    #[serde(rename = "ETag")]
    etag: &'a str,
    size: i64,
    storage_class: &'a str,
}
#[derive(Serialize)]
#[serde(rename_all = "PascalCase")]
struct Listing<'a> {
    #[serde(skip_serializing_if = "Vec::is_empty")]
    common_prefixes: Vec<Value>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    contents: Vec<Listed<'a>>,
    #[serde(skip_serializing_if = "str::is_empty")]
    continuation_token: &'a str,
    #[serde(skip_serializing_if = "str::is_empty")]
    delimiter: &'a str,
    is_truncated: bool,
    key_count: i64,
    name: &'a str,
    #[serde(skip_serializing_if = "str::is_empty")]
    next_continuation_token: &'a str,
    prefix: &'a str,
    response_metadata: Value,
    #[serde(skip_serializing_if = "str::is_empty")]
    start_after: &'a str,
}
fn listing(r: &Native) -> Reply {
    let Some(doc) = document(r) else {
        return malformed();
    };
    let root = doc.root_element();
    let mut contents = Vec::new();
    let mut common_prefixes = Vec::new();
    for n in root.children() {
        if n.has_tag_name("Contents") {
            contents.push(Listed {
                key: text(n, "Key"),
                last_modified: text(n, "LastModified"),
                etag: text(n, "ETag"),
                size: text(n, "Size").parse().unwrap_or(0),
                storage_class: text(n, "StorageClass"),
            });
        } else if n.has_tag_name("CommonPrefixes") {
            common_prefixes.push(json!({"Prefix":text(n,"Prefix")}))
        }
    }
    result(Listing {
        common_prefixes,
        contents,
        continuation_token: text(root, "ContinuationToken"),
        delimiter: text(root, "Delimiter"),
        is_truncated: text(root, "IsTruncated") == "true",
        key_count: text(root, "KeyCount").parse().unwrap_or(0),
        name: text(root, "Name"),
        next_continuation_token: text(root, "NextContinuationToken"),
        prefix: text(root, "Prefix"),
        response_metadata: json!({"HTTPStatusCode":r.status().as_u16()}),
        start_after: text(root, "StartAfter"),
    })
}

fn delete(g: &mut Gateway<'_>, input: Batch) -> Reply {
    use crate::roles::xml::escape;
    let mut xml = String::from("<Delete>");
    for item in input.delete.objects.unwrap_or_default() {
        let Object { key, versionid } = item.unwrap_or_default();
        let key = key.unwrap_or_default();
        if !valid(&key) || versionid.as_deref().is_some_and(|s| !valid(s)) {
            return invalid("An object key or version ID has a control character.");
        }
        xml.push_str(&format!("<Object><Key>{}</Key>", escape(&key)));
        if let Some(version) = versionid {
            xml.push_str(&format!("<VersionId>{}</VersionId>", escape(&version)))
        }
        xml.push_str("</Object>");
    }
    xml.push_str(if input.delete.quiet.unwrap_or_default() {
        "<Quiet>true</Quiet></Delete>"
    } else {
        "<Quiet>false</Quiet></Delete>"
    });
    let digest = STANDARD.encode(Sha256::digest(xml.as_bytes()));
    let req = g
        .request("POST", &format!("/{}?delete=", input.bucket))
        .header("x-amz-checksum-sha256", digest)
        .body(xml.into_bytes());
    let r = match g.s3(req) {
        Ok(r) => r,
        Err(e) => return e,
    };
    if r.status().as_u16() >= 300 {
        return error(&r);
    }
    if r.body().len() > 1 << 20 {
        return malformed();
    }
    let Some(doc) = document(&r) else {
        return malformed();
    };
    let mut deleted = Vec::new();
    let mut errors = Vec::new();
    for n in doc.root_element().children().filter(Node::is_element) {
        let dst = if n.has_tag_name("Deleted") {
            &mut deleted
        } else if n.has_tag_name("Error") {
            &mut errors
        } else {
            continue;
        };
        dst.push(Outcome {
            key: text(n, "Key"),
            version_id: text(n, "VersionId"),
            delete_marker: (text(n, "DeleteMarker") == "true").then_some(true),
            delete_marker_version_id: text(n, "DeleteMarkerVersionId"),
            code: text(n, "Code"),
            message: text(n, "Message"),
        });
    }
    result(Outcomes {
        deleted,
        errors,
        response_metadata: json!({"HTTPStatusCode":r.status().as_u16()}),
    })
}

#[derive(Serialize)]
#[serde(rename_all = "PascalCase")]
struct Outcome<'a> {
    key: &'a str,
    #[serde(skip_serializing_if = "str::is_empty")]
    version_id: &'a str,
    #[serde(skip_serializing_if = "Option::is_none")]
    delete_marker: Option<bool>,
    #[serde(skip_serializing_if = "str::is_empty")]
    delete_marker_version_id: &'a str,
    #[serde(skip_serializing_if = "str::is_empty")]
    code: &'a str,
    #[serde(skip_serializing_if = "str::is_empty")]
    message: &'a str,
}
#[derive(Serialize)]
#[serde(rename_all = "PascalCase")]
struct Outcomes<'a> {
    #[serde(skip_serializing_if = "Vec::is_empty")]
    deleted: Vec<Outcome<'a>>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    errors: Vec<Outcome<'a>>,
    response_metadata: Value,
}
