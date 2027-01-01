//! The media type that net/http states for an answer without one. Browsers and
//! programs got it before, so an answer that passes here still has it.
use super::site::{self, Error};
use http::{
    HeaderValue, Response, StatusCode,
    header::{CONTENT_ENCODING, CONTENT_LENGTH, CONTENT_TYPE},
};
use http_body_util::BodyExt;
use hyper::body::{Body, Bytes, Frame};
use std::{
    pin::Pin,
    task::{Context, Poll},
};

/// What a parser of HTML looks at.
const SNIFFED: usize = 512;
const TAGS: [&str; 16] = [
    "<!DOCTYPE HTML",
    "<HTML",
    "<HEAD",
    "<SCRIPT",
    "<IFRAME",
    "<H1",
    "<DIV",
    "<FONT",
    "<TABLE",
    "<A",
    "<STYLE",
    "<TITLE",
    "<B",
    "<BODY",
    "<BR",
    "<P",
];
const STARTS: [(&[u8], &str); 18] = [
    (b"%PDF-", "application/pdf"),
    (b"%!PS-Adobe-", "application/postscript"),
    (b"\xfe\xff", "text/plain; charset=utf-16be"),
    (b"\xff\xfe", "text/plain; charset=utf-16le"),
    (b"\xef\xbb\xbf", "text/plain; charset=utf-8"),
    (b"\x00\x00\x01\x00", "image/x-icon"),
    (b"\x00\x00\x02\x00", "image/x-icon"),
    (b"BM", "image/bmp"),
    (b"GIF87a", "image/gif"),
    (b"GIF89a", "image/gif"),
    (b"\x89PNG\x0d\x0a\x1a\x0a", "image/png"),
    (b"\xff\xd8\xff", "image/jpeg"),
    (b"ID3", "audio/mpeg"),
    (b"OggS\x00", "application/ogg"),
    (b"\x1a\x45\xdf\xa3", "video/webm"),
    (b"PK\x03\x04", "application/zip"),
    (b"\x1f\x8b\x08", "application/x-gzip"),
    (b"\x00asm", "application/wasm"),
];

/// <https://mimesniff.spec.whatwg.org/>, as net/http applies it.
fn kind(data: &[u8]) -> &'static str {
    let data = &data[..data.len().min(SNIFFED)];
    let blank = |b: &u8| matches!(b, b'\t' | b'\n' | b'\x0c' | b'\r' | b' ');
    let first = data.iter().position(|b| !blank(b)).unwrap_or(data.len());
    let text = &data[first..];
    let tag = |tag: &str| {
        let end = tag.len();
        text.len() > end
            && text[..end].eq_ignore_ascii_case(tag.as_bytes())
            && matches!(text[end], b' ' | b'>')
    };
    if TAGS.iter().any(|name| tag(name)) || text.starts_with(b"<!--") {
        return "text/html; charset=utf-8";
    }
    if text.starts_with(b"<?xml") {
        return "text/xml; charset=utf-8";
    }
    if let Some((_, kind)) = STARTS.iter().find(|(start, _)| data.starts_with(start)) {
        return kind;
    }
    if data.len() > 11 && data.starts_with(b"RIFF") {
        match &data[8..] {
            [b'W', b'E', b'B', b'P', b'V', b'P', ..] => return "image/webp",
            [b'W', b'A', b'V', b'E', ..] => return "audio/wave",
            [b'A', b'V', b'I', b' ', ..] => return "video/avi",
            _ => {}
        }
    }
    let binary = |b: &u8| matches!(b, 0x00..=0x08 | 0x0b | 0x0e..=0x1a | 0x1c..=0x1f);
    if text.iter().any(binary) {
        return "application/octet-stream";
    }
    "text/plain; charset=utf-8"
}

/// States the type of an answer that has content and no type.
pub async fn typed(reply: Response<site::Body>) -> Response<site::Body> {
    let (mut parts, mut body) = reply.into_parts();
    let silent = parts.status.is_informational()
        || matches!(
            parts.status,
            StatusCode::NO_CONTENT | StatusCode::NOT_MODIFIED
        )
        || parts.headers.contains_key(CONTENT_TYPE)
        || parts.headers.contains_key(CONTENT_ENCODING);
    if silent {
        return Response::from_parts(parts, body);
    }
    let length = Body::size_hint(&body).exact();
    let first = loop {
        match body.frame().await {
            None => break None,
            Some(Ok(frame)) => match frame.into_data() {
                Ok(data) if data.is_empty() => {}
                Ok(data) => break Some(Ok(data)),
                Err(_) => break None, // Trailers, which this program does not pass on.
            },
            Some(Err(error)) => break Some(Err(error)),
        }
    };
    if let Some(Ok(start)) = &first {
        let kind = HeaderValue::from_static(kind(start));
        parts.headers.insert(CONTENT_TYPE, kind);
    }
    if let Some(length) = length {
        let header = parts.headers.entry(CONTENT_LENGTH);
        header.or_insert(length.into());
    }
    Response::from_parts(parts, Joined(first, body).boxed_unsync())
}

/// A content whose start was read, or failed.
struct Joined(Option<Result<Bytes, Error>>, site::Body);

impl Body for Joined {
    type Data = Bytes;
    type Error = Error;

    fn poll_frame(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
    ) -> Poll<Option<Result<Frame<Bytes>, Error>>> {
        match self.0.take() {
            Some(first) => Poll::Ready(Some(first.map(Frame::data))),
            None => Pin::new(&mut self.1).poll_frame(cx),
        }
    }
}

#[test]
fn a_type_follows_the_first_bytes() {
    for (data, expected) in [
        (&b" \n<!doctype html>"[..], "text/html; charset=utf-8"),
        (b"<p", "text/plain; charset=utf-8"),
        (b"<?xml version", "text/xml; charset=utf-8"),
        (b"{}", "text/plain; charset=utf-8"),
        (b"\x89PNG\x0d\x0a\x1a\x0a", "image/png"),
        (b"a\0", "application/octet-stream"),
    ] {
        assert_eq!(kind(data), expected);
    }
}
