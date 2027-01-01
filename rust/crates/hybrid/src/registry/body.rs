//! The contents of requests and answers that pass as streams.
#![expect(
    clippy::disallowed_types,
    reason = "the unnamed files of a native host"
)]
use http::{HeaderValue, Response, StatusCode, header};
use http_body_util::{BodyExt, Empty, Full, combinators::UnsyncBoxBody};
use hyper::body::{Body as HttpBody, Bytes, Frame, Incoming};
use std::{
    fs::File,
    io,
    pin::Pin,
    sync::Arc,
    task::{Context, Poll},
};
use tokio::sync::mpsc;

pub type Error = Box<dyn std::error::Error + Send + Sync>;
pub type Body = UnsyncBoxBody<Bytes, Error>;

/// How much of a file is read at once.
const CHUNK: usize = 256 << 10;

pub fn full(data: impl Into<Bytes>) -> Body {
    Full::new(data.into())
        .map_err(|never| match never {})
        .boxed_unsync()
}

pub fn empty() -> Body {
    Empty::new().map_err(|never| match never {}).boxed_unsync()
}

pub fn stream(content: Incoming) -> Body {
    content.map_err(Error::from).boxed_unsync()
}

/// The answer that net/http writes for an error.
pub fn refusal(status: StatusCode, message: &str) -> Response<Body> {
    let mut reply = Response::new(full(format!("{message}\n")));
    *reply.status_mut() = status;
    let headers = reply.headers_mut();
    headers.insert(
        header::CONTENT_TYPE,
        HeaderValue::from_static("text/plain; charset=utf-8"),
    );
    headers.insert(
        header::X_CONTENT_TYPE_OPTIONS,
        HeaderValue::from_static("nosniff"),
    );
    reply
}

/// Reads a part of a file. Every reader has its own place in it.
pub fn read_at(file: &File, place: u64, length: usize) -> io::Result<Vec<u8>> {
    let mut content = vec![0; length];
    let mut done = 0;
    while done < length {
        let at = place + done as u64;
        #[cfg(unix)]
        let count = std::os::unix::fs::FileExt::read_at(file, &mut content[done..], at)?;
        #[cfg(windows)]
        let count = std::os::windows::fs::FileExt::seek_read(file, &mut content[done..], at)?;
        if count == 0 {
            return Err(io::ErrorKind::UnexpectedEof.into());
        }
        done += count;
    }
    Ok(content)
}

struct Chunks(mpsc::Receiver<io::Result<Vec<u8>>>);

impl HttpBody for Chunks {
    type Data = Bytes;
    type Error = Error;

    fn poll_frame(
        mut self: Pin<&mut Self>,
        context: &mut Context<'_>,
    ) -> Poll<Option<Result<Frame<Bytes>, Error>>> {
        self.0.poll_recv(context).map(|chunk| {
            chunk.map(|data| {
                data.map(|data| Frame::data(data.into()))
                    .map_err(Error::from)
            })
        })
    }
}

/// The first `size` bytes of a file. A thread reads them, because a file can wait.
pub fn file(file: Arc<File>, size: u64) -> Body {
    let (sender, receiver) = mpsc::channel(4);
    tokio::task::spawn_blocking(move || {
        let mut place = 0;
        while place < size {
            let length = CHUNK.min(usize::try_from(size - place).unwrap_or(CHUNK));
            let chunk = read_at(&file, place, length);
            let failed = chunk.is_err();
            if sender.blocking_send(chunk).is_err() || failed {
                return; // The client has left.
            }
            place += length as u64;
        }
    });
    Chunks(receiver).boxed_unsync()
}

/// Collects a content of at most `limit` bytes.
pub async fn collect(content: Body, limit: usize) -> Option<Bytes> {
    let content = http_body_util::Limited::new(content, limit);
    Some(content.collect().await.ok()?.to_bytes())
}
