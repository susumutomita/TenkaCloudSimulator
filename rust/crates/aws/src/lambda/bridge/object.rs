use super::*;
use base64::{
    Engine, alphabet,
    engine::general_purpose::{GeneralPurpose, GeneralPurposeConfig, STANDARD},
};
use percent_encoding::{NON_ALPHANUMERIC, utf8_percent_encode};
use tenka_sim_rules::buckets::valid_name;

const MAX_BODY: usize = 32 << 10;
const DECODE: GeneralPurpose = GeneralPurpose::new(
    &alphabet::STANDARD,
    GeneralPurposeConfig::new().with_decode_allow_trailing_bits(true),
);

pub(super) fn call(g: &mut Gateway<'_>, op: &str, fields: Vec<(String, &RawValue)>) -> Reply {
    let bad = || invalid("Use a valid bucket and object key.");
    let mut args = BTreeMap::new();
    // The struct decoder checks every occurrence, but the parameter map
    // checks null only on the final value for each field.
    let mut unsupported = false;
    let mut nulls = std::collections::BTreeSet::new();
    let put = op == "PutObject";
    for (field, v) in fields {
        let k = field.to_ascii_lowercase();
        let known = matches!(
            k.as_str(),
            "bucket" | "key" | "contenttype" | "body" | "versionid"
        );
        let allowed = match field.as_str() {
            "Bucket" | "Key" => true,
            "VersionId" => !put,
            "ContentType" | "Body" => put,
            _ => false,
        };
        unsupported |= !allowed;
        if known {
            if v.get() == "null" {
                nulls.insert(field);
                continue;
            }
            let Ok(value) = serde_json::from_str::<String>(v.get()) else {
                return bad();
            };
            nulls.remove(&field);
            args.insert(k, value);
        }
    }
    let get = |name: &str| args.get(name).map_or("", String::as_str);
    let (bucket, key) = (get("bucket"), get("key"));
    if !valid_name(bucket) || key.is_empty() {
        return bad();
    }
    if unsupported || !nulls.is_empty() {
        return invalid("Unsupported or non-string local object parameter.");
    }
    let mut path = format!("/{bucket}/{}", utf8_percent_encode(key, NON_ALPHANUMERIC));
    if let Some(version) = args.get("versionid") {
        path.push_str("?versionId=");
        path.push_str(&utf8_percent_encode(version, NON_ALPHANUMERIC).to_string());
    }
    let method = match op {
        "GetObject" => "GET",
        "DeleteObject" => "DELETE",
        _ => "PUT",
    };
    let mut request = g.request(method, &path);
    let mut data = Vec::new();
    if put {
        let body = args
            .get("body")
            .and_then(|v| DECODE.decode(v.replace(['\n', '\r'], "")).ok());
        let Some(bytes) = body.filter(|v| v.len() <= MAX_BODY) else {
            return invalid("Object Body must be base64 data of at most 32 KiB.");
        };
        data = bytes;
        if !get("contenttype").is_empty() {
            request = request.header("content-type", get("contenttype"));
        }
    }
    let response = match g.s3(request.body(data)) {
        Ok(r) => r,
        Err(e) => return e,
    };
    if response.body().len() > CAPACITY {
        return large();
    }
    if response.status().as_u16() >= 300 {
        return bucket::error(&response);
    }
    let mut out = json!({"ResponseMetadata":{"HTTPStatusCode":response.status().as_u16()}});
    let header = |key: &str| {
        response
            .headers()
            .get(key)
            .and_then(|h| std::str::from_utf8(h.as_bytes()).ok())
            .unwrap_or_default()
    };
    for (key, field) in [("etag", "ETag"), ("x-amz-version-id", "VersionId")] {
        let v = header(key);
        if !v.is_empty() {
            out[field] = v.into()
        }
    }
    let marker = header("x-amz-delete-marker");
    if !marker.is_empty() {
        out["DeleteMarker"] = (marker == "true").into()
    }
    if op == "GetObject" {
        if response.body().len() > MAX_BODY {
            return failure(
                "EntityTooLarge",
                "Local SDK object bodies support at most 32 KiB.",
                400,
            );
        }
        out["Body"] = STANDARD.encode(response.body()).into();
        out["ContentLength"] = header("content-length")
            .parse::<usize>()
            .unwrap_or(response.body().len())
            .into();
        out["ContentType"] = header("content-type").into();
    }
    result(out)
}
