#![allow(
    clippy::disallowed_methods,
    reason = "fixed in-memory response timestamps"
)]
use super::*;
use std::{
    pin::Pin,
    task::{Context, Poll},
    time::{Instant, SystemTime},
};
use tokio::io::ReadBuf;

const FINAL: &str = "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n";
const INFO: &str = "HTTP/1.1 103 Hint\r\n\r\n";
fn now() -> Time {
    Time {
        epoch: SystemTime::UNIX_EPOCH,
        monotonic: Instant::now(),
    }
}

#[tokio::test]
async fn cumulative_budgets_and_syntax() {
    let padded = |n: usize| {
        format!(
            "HTTP/1.1 200 OK\r\nX: {}\r\n\r\n",
            "x".repeat(n - "HTTP/1.1 200 OK\r\nX: \r\n\r\n".len())
        )
    };
    let fields = |name: &str, n| format!("HTTP/1.1 200 OK\r\n{}\r\n", name.repeat(n));
    let cases = [
        ("HTTP/1.0 404 Missing\r\n\r\n".into(), 404),
        ("HTTP/1.1   302 Redirect\r\nLocation: /\r\n\r\n".into(), 302),
        (INFO.repeat(8) + FINAL, 200),
        (INFO.repeat(9) + FINAL, 0),
        (fields("X-A: a\r\n", 64), 200),
        (fields("X-A: a\r\n", 65), 0),
        (fields("Content-Length: 0\r\n", 65), 0),
        (
            format!("HTTP/1.1 103 Hint\r\n{}\r\n", "X: a\r\n".repeat(8)).repeat(8) + FINAL,
            0,
        ),
        (padded(8192), 200),
        (padded(8193), 0),
        (format!("HTTP/1.1 200 {}\r\n\r\n", "x".repeat(8192)), 0),
        (
            format!("HTTP/1.1 103 Hint\r\nX: {}\r\n\r\n", "x".repeat(1050)).repeat(8) + FINAL,
            0,
        ),
        ("HTTP/1.1 101 Switching Protocols\r\n\r\n".into(), 0),
        ("HTTP/2.0 200 OK\r\n\r\n".into(), 0),
        ("HTTP/1.1 600 Bad\r\n\r\n".into(), 0),
        ("HTTP/1.1 599\r\n\r\n".into(), 599),
        ("HTTP/1.1 099\r\n\r\n".into(), 0),
        ("garbage\r\n\r\n".into(), 0),
        ("HTTP/1.1 200 OK\r\nX: partial".into(), 0),
        ("HTTP/1.1 200 OK\n\n".into(), 0),
        ("HTTP/1.1 200 OK\r\nX: a\r\n folded\r\n\r\n".into(), 0),
        (
            "HTTP/1.1 200 OK\r\nContent-Length: 1\r\nContent-Length: 2\r\n\r\n".into(),
            0,
        ),
    ];
    for (i, (raw, status)) in cases.iter().enumerate() {
        let received = now();
        let result = read(&mut raw.as_bytes(), || {
            assert!(*status != 0);
            received
        })
        .await;
        assert_eq!(
            result,
            if *status == 0 {
                Err(Error::HttpResponse)
            } else {
                Ok((*status, received))
            },
            "case {i}"
        );
    }
}
#[tokio::test]
async fn transfer_and_mime_field_semantics() {
    for (version, fields, success) in [
        ("1.1", "X: a\t b", true),
        ("1.1", "Bad name: accepted", true),
        ("1.1", "X:\0", false),
        ("1.1", "Bad/name: v", false),
        ("1.1", "NoColon", false),
        ("1.1", ": empty", false),
        ("1.1", "content-Length: 0\r\nContent-Length: 0\t", true),
        ("1.1", "Content-Length: 9223372036854775807", true),
        ("1.1", "Content-Length: 9223372036854775808", false),
        ("1.1", "Content-Length: +3", false),
        ("1.1", "Content-Length:", false),
        ("1.0", "Transfer-Encoding: gzip", true),
        ("1.1", "Transfer-Encoding: gzip", false),
        ("1.1", "Transfer-Encoding: ChUnKeD", true),
        (
            "1.1",
            "Transfer-Encoding: chunked\r\nTransfer-Encoding: chunked",
            false,
        ),
        ("1.1", "Trailer: Content-Length", true),
        (
            "1.1",
            "Trailer: Custom, Content-Length\r\nTransfer-Encoding: chunked",
            false,
        ),
    ] {
        let raw = format!("HTTP/{version} 200\r\n{fields}\r\n\r\n");
        assert_eq!(
            read(&mut raw.as_bytes(), now).await.is_ok(),
            success,
            "{fields}"
        );
    }
}

struct Fragmented<'a>(&'a [u8]);
impl AsyncRead for Fragmented<'_> {
    fn poll_read(
        mut self: Pin<&mut Self>,
        _: &mut Context<'_>,
        out: &mut ReadBuf<'_>,
    ) -> Poll<std::io::Result<()>> {
        let (head, tail) = self.0.split_first().expect("unexpected read past header");
        out.put_slice(&[*head]);
        self.0 = tail;
        Poll::Ready(Ok(()))
    }
}
#[tokio::test]
async fn timestamp_once_after_final_header_without_body_read() {
    let mut stream=Fragmented(b"HTTP/1.1 100 Continue\r\n\r\nHTTP/1.1 503 Busy\r\nX: \xff\r\nContent-Length: 99999\r\n\r\n");
    let t = now();
    assert_eq!(read(&mut stream, || t).await, Ok((503, t)));
    assert!(stream.0.is_empty());
}
