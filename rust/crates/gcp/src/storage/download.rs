//! The bytes of an object, or the range of them that a request names.
use super::{objects::Object, *};
use std::fmt::Write;

pub fn reply(call: &Call, request: &Input, object: &Object) -> Result<Reply> {
    let tag = format!("\"{}\"", object.etag());
    let all = object.data.len();
    let range = header(request, "range");
    // The rest of another version does not continue what the client has. No
    // answer has a Last-Modified, so a date never matches (RFC 9110, 13.1.5).
    let continues = headers(request, "if-range").is_none_or(|known| known == tag);
    let mut reply = Response::builder();
    let mut data = &object.data[..];
    if continues && !range.is_empty() {
        match byte_range(&range, all) {
            Ok((first, last)) => {
                data = &data[first..=last];
                reply = reply
                    .status(206)
                    .header("content-range", format!("bytes {first}-{last}/{all}"));
            }
            Err(refusal) => {
                let outside = refusal.code == 416;
                let mut reply = refused(call.host, refusal.into())?;
                if outside {
                    let range = http::HeaderValue::try_from(format!("bytes */{all}"))
                        .map_err(http::Error::from)?;
                    reply.headers_mut().insert("content-range", range);
                }
                return Ok(reply);
            }
        }
    }
    let file = match object.name.rsplit('/').next() {
        None | Some("") => "object",
        Some(file) => file,
    };
    Ok(reply
        .header("content-disposition", attachment(file))
        .header("content-type", object.content_type.trim().as_bytes())
        .header("content-length", data.len())
        .header("accept-ranges", "bytes")
        .header("x-goog-generation", object.version.generation)
        .header("x-goog-metageneration", object.version.metageneration)
        .header("x-goog-storage-class", "STANDARD")
        .header("x-goog-stored-content-length", all)
        .header(
            "x-goog-hash",
            format!("crc32c={},md5={}", object.crc32c, object.md5),
        )
        .header("etag", tag)
        .body(data.to_vec())?)
}

/// A Content-Disposition (RFC 6266) for a name with any characters.
fn attachment(file: &str) -> String {
    let special = |b: u8| b"()<>@,;:\\\"/[]?=".contains(&b);
    let mut out = String::from("attachment; filename");
    if file
        .bytes()
        .any(|b| !(b' '..=b'~').contains(&b) && b != b'\t')
    {
        out.push_str("*=utf-8''");
        for b in file.bytes() {
            if b.is_ascii_graphic() && !special(b) && !b"*'%".contains(&b) {
                out.push(b.into());
            } else {
                write!(out, "%{b:02X}").expect("a String takes all text");
            }
        }
    } else if file.bytes().all(|b| b.is_ascii_graphic() && !special(b)) {
        out.push('=');
        out.push_str(file);
    } else {
        out.push_str("=\"");
        out.push_str(&file.replace('\\', "\\\\").replace('"', "\\\""));
        out.push('"');
    }
    out
}

#[cfg(test)]
#[test]
fn a_file_name_is_a_token_a_quoted_text_or_encoded() {
    assert_eq!(attachment("a.txt"), "attachment; filename=a.txt");
    assert_eq!(attachment("a \"b\\"), r#"attachment; filename="a \"b\\""#);
    assert_eq!(
        attachment("雪 *"),
        "attachment; filename*=utf-8''%E9%9B%AA%20%2A"
    );
}
