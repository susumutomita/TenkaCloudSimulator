//! Hyper rejects literal quotes in a query before the provider can read it.
//! Buffer only a possible opening Sakura request line, inside Hyper's existing
//! read deadline. Never scan headers, payloads or subsequent stream bytes.
use crate::profile::Transport;
use std::{
    io,
    pin::Pin,
    task::{Context, Poll},
};
use tokio::io::{AsyncRead, AsyncWrite, ReadBuf};

const START: &[u8] = b"GET /_simulator/providers/sakura/cloud/zone/";
const LINE_LIMIT: usize = 8192 + 256;

pub(super) fn stream(socket: Box<dyn Transport>, zone: Option<String>) -> Box<dyn Transport> {
    let Some(zone) = zone else {
        return socket;
    };
    Box::new(OpeningLine {
        socket,
        zone,
        pending: Vec::new(),
        sent: 0,
        ready: false,
    })
}

struct OpeningLine {
    socket: Box<dyn Transport>,
    zone: String,
    pending: Vec<u8>,
    sent: usize,
    ready: bool,
}

impl OpeningLine {
    fn inspect(&mut self, start: usize) {
        let n = self.pending.len().min(START.len());
        if self.pending[..n] != START[..n] {
            self.ready = true;
            return;
        }
        let Some(end) = self.pending[start..]
            .iter()
            .position(|b| *b == b'\n')
            .map(|n| n + start)
        else {
            self.ready = self.pending.len() >= LINE_LIMIT;
            return;
        };
        self.ready = true;
        let Ok(line) = std::str::from_utf8(&self.pending[..end]) else {
            return;
        };
        let Some((target, version)) = line.rsplit_once(' ') else {
            return;
        };
        if !matches!(version, "HTTP/1.1\r" | "HTTP/1.0\r") {
            return;
        }
        let Some((path, query)) = target.split_once('?') else {
            return;
        };
        let Some(kind) = path.strip_prefix(&format!(
            "GET /_simulator/providers/sakura/cloud/zone/{}/api/cloud/1.1/",
            self.zone
        )) else {
            return;
        };
        if let Some(encoded) = tenka_simulator::sakura_directory_query(kind, query) {
            self.pending
                .splice(path.len() + 1..target.len(), encoded.bytes());
        }
    }
}

impl AsyncRead for OpeningLine {
    fn poll_read(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &mut ReadBuf<'_>,
    ) -> Poll<io::Result<()>> {
        if buf.remaining() == 0 {
            return Poll::Ready(Ok(()));
        }
        while !self.ready {
            let mut bytes = [0; 1024];
            let size = bytes.len().min(LINE_LIMIT - self.pending.len());
            let mut part = ReadBuf::new(&mut bytes[..size]);
            std::task::ready!(Pin::new(&mut self.socket).poll_read(cx, &mut part))?;
            if part.filled().is_empty() {
                self.ready = true;
                break;
            }
            let start = self.pending.len();
            self.pending.extend_from_slice(part.filled());
            self.inspect(start);
        }
        if self.sent == self.pending.len() {
            return Pin::new(&mut self.socket).poll_read(cx, buf);
        }
        let end = self.pending.len().min(self.sent + buf.remaining());
        buf.put_slice(&self.pending[self.sent..end]);
        self.sent = end;
        if end == self.pending.len() {
            self.pending = Vec::new();
            self.sent = 0;
        }
        Poll::Ready(Ok(()))
    }
}

impl AsyncWrite for OpeningLine {
    fn poll_write(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        bytes: &[u8],
    ) -> Poll<io::Result<usize>> {
        Pin::new(&mut self.socket).poll_write(cx, bytes)
    }
    fn poll_flush(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        Pin::new(&mut self.socket).poll_flush(cx)
    }
    fn poll_shutdown(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        Pin::new(&mut self.socket).poll_shutdown(cx)
    }
}

#[test]
fn fragmented_directory_line_preserves_following_bytes() {
    let path = "GET /_simulator/providers/sakura/cloud/zone/is1a/api/cloud/1.1/zone?";
    let tail = " HTTP/1.1\r\nHost: localhost\r\n\r\n";
    let query = r#"{"Filter":{"Name":"tk%201"},"Include":"Name"}"#;
    let initial = format!("{path}{query}");
    let mut line = OpeningLine {
        socket: Box::new(io::Cursor::new(Vec::<u8>::new())),
        zone: "is1a".into(),
        pending: Vec::new(),
        sent: 0,
        ready: false,
    };
    for (i, b) in initial.bytes().enumerate() {
        line.pending.push(b);
        line.inspect(i);
        assert!(!line.ready);
    }
    line.pending.extend_from_slice(tail.as_bytes());
    line.inspect(initial.len());
    assert!(line.ready);
    let expected = format!("{path}{}{tail}", query.replace('"', "%22"));
    assert_eq!(line.pending, expected.as_bytes());
    for invalid in [
        r#"{"Count":}"#,
        r#"{"Filter":{"Name":null}}"#,
        r#"{"Other":1}"#,
    ] {
        assert!(tenka_simulator::sakura_directory_query("zone", invalid).is_none());
    }
    assert!(tenka_simulator::sakura_directory_query("zone/31001", query).is_none());
}
