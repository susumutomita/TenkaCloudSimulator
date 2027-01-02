//! Objects that are too large for one request to the AWS Emulator, although Amazon
//! S3 takes up to 5 GiB. Tenka stores them in parts, as the AWS SDKs do.
use crate::{
    Input, Reply,
    clock::Ctx,
    emulator::{Call, Emulator},
    failure::xml_text,
    form::{Form, unescape},
    sign::{Signature, Signer, UNSIGNED_TRAILER, header},
};
use anyhow::{Context, Result, bail};
use http::{
    HeaderMap, Method, StatusCode,
    header::{CONTENT_LENGTH, CONTENT_TYPE, ETAG},
};

/// The size of a part.
pub const PART: usize = 8 << 20;
/// The emulator accepts no request with more.
pub const BODY: usize = 16 << 20;

/// Sends one S3 request for an object.
pub type Send<'a> = &'a dyn Fn(Method, Form, HeaderMap, Vec<u8>) -> Result<Reply>;

fn text(answer: &[u8], root: Option<&str>, name: &str) -> String {
    let found = || {
        let text = std::str::from_utf8(answer).ok()?;
        let document = roxmltree::Document::parse(text).ok()?;
        let top = document.root_element();
        if root.is_some_and(|root| top.tag_name().name() != root) {
            return None;
        }
        let node = top.children().find(|n| n.tag_name().name() == name)?;
        node.text().map(String::from)
    };
    found().unwrap_or_default()
}

fn failed(answer: &[u8]) -> bool {
    std::str::from_utf8(answer)
        .ok()
        .and_then(|text| {
            let document = roxmltree::Document::parse(text).ok()?;
            Some(document.root_element().tag_name().name() == "Error")
        })
        .unwrap_or_default()
}

/// Stores an object with one request or, if it is large, in parts. It returns the
/// last answer. An upload that fails is aborted.
pub fn store(send: Send<'_>, headers: HeaderMap, data: Vec<u8>) -> Result<Reply> {
    if data.len() <= PART {
        return send(Method::PUT, Form::default(), headers, data);
    }
    in_parts(send, headers, &data)
}

pub fn in_parts(send: Send<'_>, headers: HeaderMap, data: &[u8]) -> Result<Reply> {
    let started = send(
        Method::POST,
        Form::of([("uploads", "")]),
        headers,
        Vec::new(),
    )?;
    if started.status() != StatusCode::OK {
        return Ok(started);
    }
    let id = text(started.body(), None, "UploadId");
    if id.is_empty() {
        bail!("the object store gave an upload without an ID");
    }
    let answer = parts(send, &id, data);
    if !matches!(&answer, Ok(reply) if reply.status() == StatusCode::OK) {
        let _ = send(
            Method::DELETE,
            Form::of([("uploadId", id.as_str())]),
            HeaderMap::new(),
            Vec::new(),
        );
    }
    answer
}

fn parts(send: Send<'_>, id: &str, data: &[u8]) -> Result<Reply> {
    let mut whole = String::from("<CompleteMultipartUpload>");
    for (i, part) in data.chunks(PART).enumerate() {
        let number = (i + 1).to_string();
        let query = Form::of([("partNumber", number.as_str()), ("uploadId", id)]);
        let reply = send(Method::PUT, query, HeaderMap::new(), part.to_vec())?;
        if reply.status() != StatusCode::OK {
            return Ok(reply);
        }
        let tag = xml_text(header(reply.headers(), "etag"));
        whole.push_str(&format!(
            "<Part><PartNumber>{number}</PartNumber><ETag>{tag}</ETag></Part>"
        ));
    }
    whole.push_str("</CompleteMultipartUpload>");
    let mut reply = send(
        Method::POST,
        Form::of([("uploadId", id)]),
        HeaderMap::new(),
        whole.into_bytes(),
    )?;
    // S3 can answer 200 and then report a failure.
    if reply.status() == StatusCode::OK && failed(reply.body()) {
        *reply.status_mut() = StatusCode::INTERNAL_SERVER_ERROR;
    }
    Ok(reply)
}

/// Headers for which an object must stay one request: Amazon S3 computes a checksum
/// of the content, or needs the caller's key for each part.
const WHOLE: [&str; 7] = [
    "content-md5",
    "x-amz-checksum-",
    "x-amz-copy-source",
    "x-amz-sdk-checksum-algorithm",
    "x-amz-server-side-encryption-customer-",
    "x-amz-trailer",
    "x-amz-write-offset-bytes",
];

/// Whether the emulator would refuse the object of a request only for its size.
pub fn too_large(request: &Input, signature: &Signature) -> bool {
    let (bucket, key) = request.uri().path()[1..]
        .split_once('/')
        .unwrap_or_default();
    let payload = header(request.headers(), "x-amz-content-sha256");
    signature.service == "s3"
        && request.method() == Method::PUT
        && request.body().len() > BODY
        && !bucket.is_empty()
        && !key.is_empty()
        && matches!(request.uri().query(), None | Some("" | "x-id=PutObject"))
        && !payload.is_empty()
        && payload != UNSIGNED_TRAILER
        && !request
            .headers()
            .keys()
            .any(|name| WHOLE.iter().any(|prefix| name.as_str().starts_with(prefix)))
}

/// Stores the object of one request in parts and answers as for one request. The
/// signature of the request has been verified. `signer` signs the parts.
pub fn relay(
    emulator: &Emulator,
    ctx: &Ctx,
    request: &Input,
    signature: &Signature,
    signer: &Signer,
) -> Result<Reply> {
    let (mut described, mut always, mut last) =
        (HeaderMap::new(), HeaderMap::new(), HeaderMap::new());
    for (name, value) in request.headers() {
        let text = name.as_str();
        let place = match text {
            "content-encoding" => &mut described,
            _ if !signature.signs(text) && !text.starts_with("if-") => continue,
            "x-amz-expected-bucket-owner" | "x-amz-request-payer" => &mut always,
            "if-match" | "if-none-match" => &mut last,
            "x-amz-date" | "x-amz-content-sha256" | "x-amz-security-token" | "x-amz-user-agent" => {
                continue;
            }
            "content-type"
            | "cache-control"
            | "content-disposition"
            | "content-language"
            | "expires" => &mut described,
            _ if text.starts_with("x-amz-") => &mut described,
            _ => continue,
        };
        place.append(name.clone(), value.clone());
    }
    let path = unescape(&request.uri().path().replace('+', "%2B")).context("the object's path")?;
    let send = |method: Method, query: Form, mut headers: HeaderMap, body: Vec<u8>| {
        let aborts = method == Method::DELETE;
        let completes = method == Method::POST && query.has("uploadId");
        for more in [Some(&always), completes.then_some(&last)]
            .into_iter()
            .flatten()
        {
            for (name, value) in more {
                headers.append(name.clone(), value.clone());
            }
        }
        // The caller may be unable to abort, or out of time.
        let late = Ctx::lasting(super::admit::CALL);
        let (ctx, signer) = if aborts {
            (&late, emulator.operator())
        } else {
            (ctx, signer)
        };
        let mut call = Call::new(&signature.region, "s3", method, &path).query(query);
        call.headers = headers;
        call.body = body;
        emulator.call_as(ctx, signer, call)
    };
    let mut reply = in_parts(&send, described, request.body())?;
    reply.headers_mut().remove(CONTENT_LENGTH);
    if reply.status() == StatusCode::OK {
        let tag = text(reply.body(), None, "ETag");
        if tag.is_empty() {
            bail!("the object store gave an object without an ETag");
        }
        reply.headers_mut().insert(ETAG, tag.parse()?);
        reply.headers_mut().remove(CONTENT_TYPE);
        reply.body_mut().clear();
    }
    Ok(reply)
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::cell::RefCell;

    #[test]
    fn a_large_object_goes_in_parts_and_a_failure_ends_the_upload() {
        let (calls, refuse) = (RefCell::new(Vec::new()), RefCell::new(false));
        let send = |method: Method, query: Form, _: HeaderMap, body: Vec<u8>| {
            calls
                .borrow_mut()
                .push(format!("{method} {} {}", query.encode(), body.len()));
            let answer = match (method.as_str(), query.has("uploads")) {
                ("POST", true) => "<R><UploadId>u 1</UploadId></R>",
                ("POST", false) if *refuse.borrow() => "<Error><Code>InternalError</Code></Error>",
                ("POST", false) => "<R><ETag>\"all\"</ETag></R>",
                _ => "",
            };
            Ok(Reply::new(answer.as_bytes().to_vec()))
        };
        let data = vec![1; PART + 3];
        assert_eq!(
            store(&send, HeaderMap::new(), data.clone())
                .unwrap()
                .status(),
            200
        );
        assert_eq!(calls.take().len(), 4);
        refuse.replace(true);
        assert_eq!(store(&send, HeaderMap::new(), data).unwrap().status(), 500);
        assert_eq!(calls.take().last().unwrap(), "DELETE uploadId=u+1 0");
        store(&send, HeaderMap::new(), vec![1]).unwrap();
        assert_eq!(calls.take(), ["PUT  1"]);
    }
}
