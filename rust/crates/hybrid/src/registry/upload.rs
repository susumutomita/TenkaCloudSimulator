//! The content of a layer on its way to the emulator, which takes less in one request
//! than a layer can have.
#![expect(
    clippy::disallowed_types,
    reason = "the unnamed files of a native host"
)]
use super::{
    Error, Registry,
    body::{Body, read_at, refusal},
    cannot_keep, host,
    layers::{EMULATOR_LAYER, LargeLayers, ROOM},
    path::is_registry_path,
};
use crate::form::Form;
use anyhow::Result;
use http::{
    HeaderValue, Method, Request, Response, StatusCode, Uri,
    header::{AUTHORIZATION, CONTENT_RANGE, CONTENT_TYPE, HOST, LOCATION, RANGE},
};
use http_body_util::BodyExt;
use hyper::body::{Body as HttpBody, Bytes};
use sha2::{Digest, Sha256};
use std::{fs::File, io::Write, sync::Arc};
use tokio::sync::mpsc;

/// The most that one request has. The main endpoint of the emulator accepts 16 MiB.
const PART: u64 = 8 << 20;

enum Lost {
    Room,
    File(std::io::Error),
    Incomplete,
}

/// A layer in a file, because its size decides who keeps it. The file is gone when it
/// is closed.
struct Spooled {
    file: File,
    digest: String,
    size: u64,
}

fn spool(mut chunks: mpsc::Receiver<Bytes>) -> Result<Spooled, Lost> {
    let mut file = tempfile::tempfile().map_err(Lost::File)?; // readable only for this user
    let (mut sum, mut size) = (Sha256::new(), 0u64);
    while let Some(chunk) = chunks.blocking_recv() {
        size += chunk.len() as u64;
        if size > ROOM {
            return Err(Lost::Room);
        }
        sum.update(&chunk);
        file.write_all(&chunk).map_err(Lost::File)?;
    }
    let digest = format!("sha256:{}", crate::sign::hex(&sum.finalize()));
    Ok(Spooled { file, digest, size })
}

async fn receive<B>(mut content: B) -> Result<Spooled, Lost>
where
    B: HttpBody<Data = Bytes> + Unpin,
    B::Error: Into<Error>,
{
    let (sender, chunks) = mpsc::channel(16);
    let writer = tokio::task::spawn_blocking(move || spool(chunks));
    let mut whole = true;
    while let Some(frame) = content.frame().await {
        let Ok(frame) = frame else {
            whole = false;
            break;
        };
        if let Ok(data) = frame.into_data()
            && sender.send(data).await.is_err()
        {
            break; // The writer tells why.
        }
    }
    drop(sender);
    let spooled = writer.await.unwrap_or(Err(Lost::Incomplete))?;
    if whole {
        Ok(spooled)
    } else {
        Err(Lost::Incomplete)
    }
}

/// What the emulator gets of a layer: all of it, or the mark of a large one.
enum Content {
    All(Arc<File>),
    Mark(Vec<u8>),
}

impl Content {
    async fn part(&self, place: u64, length: u64) -> std::io::Result<Bytes> {
        let count = usize::try_from(length).map_err(std::io::Error::other)?;
        match self {
            Self::All(file) => {
                let file = file.clone();
                let read = move || read_at(&file, place, count).map(Bytes::from);
                tokio::task::spawn_blocking(read)
                    .await
                    .map_err(std::io::Error::other)?
            }
            Self::Mark(mark) => Ok(Bytes::copy_from_slice(mark)),
        }
    }
}

/// Gives a large layer up unless the emulator accepted its mark.
struct Pending<'a> {
    layers: &'a LargeLayers,
    digest: String,
    accepted: bool,
}

impl Drop for Pending<'_> {
    fn drop(&mut self) {
        if !self.accepted {
            self.layers.refused(&self.digest);
        }
    }
}

/// Sends the content of a layer in parts. The registry appends each part, and the
/// answer to the last request counts for the client.
pub async fn upload<B>(registry: &Registry, request: Request<B>) -> Response<Body>
where
    B: HttpBody<Data = Bytes> + Unpin,
    B::Error: Into<Error>,
{
    let (parts, content) = request.into_parts();
    let layers = &registry.line.layers;
    let spooled = match receive(content).await {
        Ok(spooled) => spooled,
        Err(lost) => return lost.reply(),
    };
    let size = spooled.size;
    let mut pending = None;
    let (content, length) = if size <= EMULATOR_LAYER {
        (Content::All(Arc::new(spooled.file)), size)
    } else {
        if layers.keep(spooled.file, &spooled.digest, size).is_err() {
            return Lost::Room.reply();
        }
        let mark = layers.mark(&spooled.digest, size);
        pending = Some(Pending {
            layers,
            digest: spooled.digest,
            accepted: false,
        });
        let length = mark.len() as u64;
        (Content::Mark(mark), length)
    };
    let asked = Request::from_parts(parts, ());
    let known = registry.place.known(host(&asked));
    let sent = send_parts(
        registry,
        &asked,
        &known,
        &content,
        length,
        pending.is_some(),
    )
    .await;
    let mut reply = match sent {
        Ok(reply) => reply,
        Err(reply) => return *reply,
    };
    if let Some(pending) = pending.as_mut().filter(|_| is_good(reply.status())) {
        pending.accepted = true;
        // A range counts the bytes of the layer, and not those of its mark.
        if reply.headers().contains_key(RANGE)
            && let Ok(range) = HeaderValue::from_str(&format!("0-{}", size - 1))
        {
            reply.headers_mut().insert(RANGE, range);
        }
    }
    super::drop_connection(reply.headers_mut());
    reply
}

fn is_good(status: StatusCode) -> bool {
    status.as_u16() < 300
}

async fn send_parts(
    registry: &Registry,
    asked: &Request<()>,
    known: &str,
    content: &Content,
    length: u64,
    large: bool,
) -> Result<Response<Body>, Box<Response<Body>>> {
    let refuse = |status, message| Box::new(refusal(status, message));
    let invalid = || refuse(StatusCode::BAD_REQUEST, "invalid upload");
    let query = Form::parse(asked.uri().query().unwrap_or_default()).ok_or_else(invalid)?;
    let mut path = asked.uri().path().to_owned();
    let mut place = 0;
    loop {
        let count = PART.min(length - place);
        let last = place + count == length;
        let part = content
            .part(place, count)
            .await
            .map_err(|_| refuse(StatusCode::BAD_REQUEST, "the layer is incomplete"))?;
        let (method, query) = if last {
            (asked.method().clone(), query.encode())
        } else {
            (Method::PATCH, String::new())
        };
        let target = match query.as_str() {
            "" => path.clone(),
            query => format!("{path}?{query}"),
        };
        let mut request = Request::builder()
            .method(method)
            .uri(target)
            .header(HOST, known)
            .header(CONTENT_TYPE, "application/octet-stream");
        for (name, wanted) in [
            (AUTHORIZATION, true),
            (CONTENT_RANGE, last && place == 0 && !large),
        ] {
            if let Some(value) = asked.headers().get(&name).filter(|_| wanted) {
                request = request.header(name, value);
            }
        }
        let request = request.body(part).map_err(|_| invalid())?;
        let reply = registry
            .line
            .send(request)
            .await
            .map_err(|_| refuse(StatusCode::BAD_GATEWAY, "the AWS Emulator does not answer"))?;
        if last || !is_good(reply.status()) {
            return Ok(reply);
        }
        let next = reply.headers().get(LOCATION);
        let next = next
            .and_then(|next| next.to_str().ok()?.parse::<Uri>().ok())
            .filter(|next| is_registry_path(next.path()));
        if let Some(next) = next {
            path = next.path().into();
        }
        // The rest of this answer does not matter, but its end does.
        let _ = reply.into_body().collect().await;
        place += count;
    }
}

impl Lost {
    fn reply(self) -> Response<Body> {
        match self {
            Self::Room => refusal(
                StatusCode::PAYLOAD_TOO_LARGE,
                "the simulator has no room for the layer",
            ),
            Self::File(error) => {
                cannot_keep(&error);
                refusal(
                    StatusCode::INSUFFICIENT_STORAGE,
                    "the simulator cannot keep a copy of the layer",
                )
            }
            Self::Incomplete => refusal(StatusCode::BAD_REQUEST, "the layer is incomplete"),
        }
    }
}
