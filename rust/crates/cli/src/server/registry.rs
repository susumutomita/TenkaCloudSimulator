//! Carry the layers of images between a connection and the registry, which
//! takes and gives them part by part. Only one part of a layer is in memory.
use http_body_util::{BodyExt, Full};
use hyper::{
    Request, Response,
    body::{Body, Bytes, Frame, SizeHint},
};
use std::{
    convert::Infallible,
    io,
    pin::Pin,
    sync::Arc,
    task::{Context, Poll, ready},
    time::Duration,
};
use tenka_sim_rules::aws::ecr::IDLE_SECONDS;
use tenka_simulator::{
    NativeHost, Simulator,
    images::{Content, Incomplete, Layer},
};
use tokio::{runtime::Handle, sync::watch, task::JoinHandle};

#[cfg(test)]
mod tests;

type Closing = watch::Receiver<bool>;

pub(super) fn selected<B>(sim: &Simulator<NativeHost>, request: &Request<B>) -> bool {
    let host = request.headers().get(hyper::header::HOST);
    host.and_then(|host| host.to_str().ok())
        .is_some_and(|host| sim.has_registry(host))
        && !super::malformed_path(request.uri())
}

/// Answer one request of docker. The registry waits for the parts of a layer,
/// so it runs outside the threads that serve connections.
pub(super) async fn serve<B>(
    sim: Arc<Simulator<NativeHost>>,
    closing: Closing,
    request: Request<B>,
) -> Result<Response<Reply>, Infallible>
where
    B: Body<Data = Bytes> + Send + Unpin + 'static,
{
    let (parts, body) = request.into_parts();
    let mut body = Arriving {
        body,
        rest: Bytes::new(),
        runtime: Handle::current(),
    };
    let active = closing.clone();
    let job = tokio::task::spawn_blocking(move || {
        let _active = active;
        sim.registry(&Request::from_parts(parts, ()), &mut body)
    });
    let answer = job.await.unwrap_or_else(|_| {
        let mut broken = Response::new(Content::Bytes(Vec::new()));
        *broken.status_mut() = hyper::StatusCode::INTERNAL_SERVER_ERROR;
        broken
    });
    Ok(answer.map(|content| match content {
        Content::Bytes(bytes) => Reply::Whole(Full::new(bytes.into())),
        Content::Layer(layer) => Reply::Layer(Sending {
            left: layer.left(),
            layer: Some(layer),
            reading: None,
            closing,
        }),
    }))
}

/// The body of a request while it arrives.
struct Arriving<B> {
    body: B,
    rest: Bytes,
    runtime: Handle,
}
impl<B: Body<Data = Bytes> + Unpin> tenka_simulator::images::Body for Arriving<B> {
    fn part(&mut self, size: usize) -> Result<Vec<u8>, Incomplete> {
        let mut part = Vec::new();
        loop {
            let taken = self.rest.split_to(self.rest.len().min(size - part.len()));
            part.extend_from_slice(&taken);
            if part.len() == size {
                return Ok(part);
            }
            let idle = Duration::from_secs(IDLE_SECONDS);
            let next = async { tokio::time::timeout(idle, self.body.frame()).await };
            match self.runtime.block_on(next).map_err(|_| Incomplete)? {
                Some(frame) => {
                    self.rest = frame
                        .map_err(|_| Incomplete)?
                        .into_data()
                        .unwrap_or_default();
                }
                // A connection that ended leaves a body shorter than declared.
                None if self.body.size_hint().lower() > 0 => return Err(Incomplete),
                None => return Ok(part),
            }
        }
    }
}

pub(super) enum Reply {
    Whole(Full<Bytes>),
    Layer(Sending),
}

/// A layer on its way to a client.
pub(super) struct Sending {
    left: u64,
    /// None while a thread reads the next part.
    layer: Option<Layer>,
    reading: Option<JoinHandle<(Layer, Option<Vec<u8>>)>>,
    closing: Closing,
}
impl Sending {
    fn poll(&mut self, cx: &mut Context<'_>) -> Poll<Option<io::Result<Frame<Bytes>>>> {
        if self.left == 0 {
            return Poll::Ready(None);
        }
        if let Some(mut layer) = self.layer.take() {
            let active = self.closing.clone();
            self.reading = Some(tokio::task::spawn_blocking(move || {
                let _active = active;
                let part = layer.next().and_then(Result::ok);
                (layer, part)
            }));
        }
        let broken = || Some(Err(io::Error::other("the layer ended early")));
        let Some(reading) = &mut self.reading else {
            return Poll::Ready(broken());
        };
        let done = ready!(Pin::new(reading).poll(cx));
        self.reading = None;
        let Ok((layer, Some(part))) = done else {
            return Poll::Ready(broken());
        };
        self.layer = Some(layer);
        self.left = self.left.saturating_sub(part.len() as u64);
        Poll::Ready(Some(Ok(Frame::data(part.into()))))
    }
}

impl Body for Reply {
    type Data = Bytes;
    type Error = io::Error;

    fn poll_frame(
        self: Pin<&mut Self>,
        cx: &mut Context<'_>,
    ) -> Poll<Option<io::Result<Frame<Bytes>>>> {
        match self.get_mut() {
            Self::Whole(body) => {
                let frame = ready!(Pin::new(body).poll_frame(cx));
                Poll::Ready(frame.map(|frame| frame.map_err(|never| match never {})))
            }
            Self::Layer(layer) => layer.poll(cx),
        }
    }

    fn is_end_stream(&self) -> bool {
        match self {
            Self::Whole(body) => body.is_end_stream(),
            Self::Layer(layer) => layer.left == 0,
        }
    }

    fn size_hint(&self) -> SizeHint {
        match self {
            Self::Whole(body) => body.size_hint(),
            Self::Layer(layer) => SizeHint::with_exact(layer.left),
        }
    }
}
