//! Query envelope validation precedes region selection. XML character and
//! modeled parameter checks follow it, so decoded keys and values stay bytes.
use crate::{
    raw::Fault,
    spec::{Route, Service},
};
use http::{Method, Request, header};
use std::collections::BTreeMap;
pub(crate) mod media;
#[cfg(test)]
mod tests;

pub type Form = BTreeMap<Vec<u8>, Vec<Vec<u8>>>;
pub const MAX_REQUEST_BYTES: usize = 256 << 10;

pub fn read(body: &[u8], limit: usize) -> Result<&[u8], Fault> {
    let max = if limit == 0 { MAX_REQUEST_BYTES } else { limit };
    if body.len() <= max {
        return Ok(body);
    }
    Err(Fault::invalid(if limit == 0 {
        "Catalog requests are limited to 256 KiB.".into()
    } else {
        format!("This operation accepts a request body of at most {limit} bytes in the simulator.")
    }))
}

// encoding/xml emits one replacement rune for each malformed byte.
pub(crate) fn xml_text(raw: &[u8]) -> String {
    let mut out = String::with_capacity(raw.len());
    for chunk in raw.utf8_chunks() {
        out.push_str(chunk.valid());
        for _ in chunk.invalid() {
            out.push(char::REPLACEMENT_CHARACTER);
        }
    }
    out
}
fn failure(kind: &str, message: impl Into<String>) -> Fault {
    Fault {
        kind: kind.into(),
        message: message.into(),
    }
}

fn unescape(s: &[u8]) -> Option<Vec<u8>> {
    let mut out = Vec::with_capacity(s.len());
    let mut bytes = s.iter().copied();
    let hex = |b: u8| char::from(b).to_digit(16).map(|n| n as u8);
    while let Some(c) = bytes.next() {
        out.push(match c {
            b'+' => b' ',
            b'%' => hex(bytes.next()?)? * 16 + hex(bytes.next()?)?,
            _ => c,
        });
    }
    Some(out)
}

/// Whether the content type is that of a form.
pub fn is_form(content_type: &[u8]) -> bool {
    media::matches(content_type)
}

/// The fields of a form or a query string. None when it is malformed.
pub fn fields(body: &[u8]) -> Option<Form> {
    // net/url counts separators before ignoring empty parameters.
    if body.contains(&b';') || body.iter().filter(|&&b| b == b'&').count() >= 10000 {
        return None;
    }
    let mut out = Form::new();
    for field in body.split(|&b| b == b'&').filter(|s| !s.is_empty()) {
        let (key, value) = field
            .iter()
            .position(|&b| b == b'=')
            .map_or((field, b"".as_slice()), |i| (&field[..i], &field[i + 1..]));
        out.entry(unescape(key)?)
            .or_default()
            .push(unescape(value)?);
    }
    Some(out)
}

/// Fault.kind is the documented Query code, except body size errors which
/// use the catalog validation fault mapping.
pub fn parse(service: &Service, r: &Request<Vec<u8>>) -> Result<(String, Form), Fault> {
    if r.method() != Method::POST
        || r.uri().path() != "/"
        || r.uri().query().is_some_and(|v| !v.is_empty())
        || !r
            .headers()
            .get(header::CONTENT_TYPE)
            .is_some_and(|v| media::matches(v.as_bytes()))
    {
        return Err(failure(
            "MalformedQueryString",
            "Use a form-encoded POST to / without a query string for Query protocol operations.",
        ));
    }
    let mut form = fields(read(r.body(), 0)?).ok_or_else(|| {
        failure(
            "MalformedQueryString",
            "The request body is not valid form encoding.",
        )
    })?;
    let mut actions = form.remove(b"Action".as_slice()).unwrap_or_default();
    if actions.first().is_none_or(Vec::is_empty) {
        return Err(failure(
            "MissingAction",
            "The request must contain the parameter Action.",
        ));
    }
    if actions.len() != 1 {
        return Err(failure(
            "MalformedQueryString",
            "The parameter Action must appear once.",
        ));
    }
    let bytes = actions.remove(0);
    let name = String::from_utf8(bytes).unwrap_or_else(|e| xml_text(e.as_bytes()));
    match service.route(&name) {
        Route::Unknown => {
            return Err(failure(
                "InvalidAction",
                format!("Unknown operation {name}."),
            ));
        }
        Route::OfficialOnly => {
            return Err(failure(
                "UnknownOperationException",
                format!(
                    "The simulator does not implement {} {name}.",
                    service.definition().title
                ),
            ));
        }
        Route::Declared { .. } => {}
    }
    let Some(versions) = form.remove(b"Version".as_slice()) else {
        return Err(failure(
            "MissingParameter",
            "The request must contain the parameter Version.",
        ));
    };
    let version = &service.model().metadata.api_version;
    if versions.len() != 1 || versions[0] != version.as_bytes() {
        return Err(failure(
            "InvalidParameterValue",
            format!("Version must be {version}."),
        ));
    }
    Ok((name, form))
}
