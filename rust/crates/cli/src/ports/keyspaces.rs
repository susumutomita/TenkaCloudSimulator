//! Messages of the CQL native protocol on the shared local TLS and admission
//! layer. What arrived is counted, not what a header says. No database turn
//! spans a socket read or write.
use super::{Client, Serve, Target, budget};
use std::{io, pin::Pin, sync::Arc, time::Duration};
use tenka_simulator::{
    NativeHost, Simulator,
    keyspaces::{Connection, Endpoint, Guest, Refusal, Turn, frame},
};
use tokio::{runtime::Handle, time::Instant};

type Engine = Simulator<NativeHost>;
/// From the header of a message to its end, so that no client keeps memory by
/// sending it slowly.
const MESSAGE: Duration = Duration::from_secs(10);
const PIECE: usize = 32 << 10;

pub(super) fn targets(engine: &Arc<Engine>) -> (String, Option<Vec<Target>>) {
    let (title, endpoints) = engine.keyspaces_targets();
    let target = |endpoint: Endpoint| Target {
        id: endpoint.view.id.clone(),
        mode: String::new(),
        view: endpoint.view.clone(),
        handler: Arc::new(Listener {
            engine: engine.clone(),
            endpoint,
        }),
    };
    let targets = endpoints.map(|list| list.into_iter().map(target).collect());
    (title, targets)
}
struct Listener {
    engine: Arc<Engine>,
    endpoint: Endpoint,
}
impl Serve for Listener {
    fn serve(&self, client: Client) -> Pin<Box<dyn Future<Output = ()> + Send>> {
        let guest = Guest::new(&self.endpoint);
        let engine = self.engine.clone();
        Box::pin(async move {
            let _ = serve(client, guest, engine).await;
        })
    }
}

// Used only inside spawn_blocking. The end of the port wakes a waiting turn.
struct Permit(budget::Client);
impl Connection for Permit {
    fn sign_in(&self) {
        self.0.sign_in();
    }
    fn holds(&self, bytes: usize) -> bool {
        self.0.holds(bytes)
    }
    fn spent(&self) -> bool {
        self.0.spent()
    }
    fn turn(&self) -> Option<impl Turn> {
        Handle::current().block_on(self.0.in_turn()).ok()
    }
}
impl Turn for budget::Turn {
    fn begin(&mut self, left: Duration) {
        self.begin_for(left);
    }
}

struct Input {
    buffer: Vec<u8>,
    start: usize,
    end: usize,
    /// When the message has to be complete. None between messages.
    by: Option<Instant>,
}
impl Input {
    async fn fill(&mut self, client: &mut Client) -> io::Result<()> {
        if self.start == self.end {
            self.start = 0;
            self.end = match self.by {
                Some(by) => client.read_by(by, &mut self.buffer).await?,
                None => client.read(&mut self.buffer).await?,
            };
            if self.end == 0 {
                return Err(io::ErrorKind::UnexpectedEof.into());
            }
        }
        Ok(())
    }
    fn take(&mut self, most: usize) -> &[u8] {
        let start = self.start;
        self.start += most.min(self.end - start);
        &self.buffer[start..self.start]
    }
    async fn exact(&mut self, client: &mut Client, mut out: &mut [u8]) -> io::Result<()> {
        while !out.is_empty() {
            self.fill(client).await?;
            let taken = self.take(out.len());
            let (done, rest) = out.split_at_mut(taken.len());
            done.copy_from_slice(taken);
            out = rest;
        }
        Ok(())
    }
    async fn skip(&mut self, client: &mut Client, mut size: usize) -> io::Result<()> {
        while size > 0 {
            self.fill(client).await?;
            size -= self.take(size).len();
        }
        Ok(())
    }

    /// Read a body, and count it twice: as the message, and as the values that
    /// are stored.
    async fn body(
        &mut self,
        client: &mut Client,
        header: &frame::Header,
    ) -> io::Result<Result<Vec<u8>, Refusal>> {
        let mut body = Vec::new();
        let mut left = header.size;
        let mut read = header.readable();
        while read.is_ok() && left > 0 {
            let size = left.min(PIECE);
            let start = body.len();
            body.resize(start + size, 0);
            self.exact(client, &mut body[start..]).await?;
            left -= size;
            if !client.budget().holds(2 * body.len()) {
                read = Err(Refusal::held());
            }
        }
        if let Err(refusal) = read {
            drop(body);
            client.budget().holds(0);
            self.skip(client, left).await?;
            return Ok(Err(refusal));
        }
        Ok(Ok(body))
    }
}

async fn send(client: &mut Client, mut bytes: &[u8]) -> io::Result<()> {
    while !bytes.is_empty() {
        match client.write(bytes).await? {
            0 => return Err(io::ErrorKind::WriteZero.into()),
            n => bytes = &bytes[n..],
        }
    }
    Ok(())
}

/// Answer one message after the other until the client leaves or breaks the
/// protocol.
async fn serve(mut client: Client, mut guest: Guest, engine: Arc<Engine>) -> io::Result<()> {
    let mut input = Input {
        buffer: vec![0; 16 << 10],
        start: 0,
        end: 0,
        by: None,
    };
    loop {
        let mut head = [0; frame::HEADER];
        let (first, rest) = head.split_at_mut(1);
        input.exact(&mut client, first).await?;
        if let Err(refusal) = frame::first(first[0]) {
            return send(&mut client, &frame::write(None, [0; 2], Err(&refusal))).await;
        }
        input.exact(&mut client, rest).await?;
        let header = frame::Header::read(head);
        let mut version = None;
        let answer = match header.fits(guest.signed()) {
            Err(refusal) => Err(refusal),
            Ok(()) => {
                // Until the client signed in it has less time anyway.
                input.by = guest.signed().then(|| Instant::now() + MESSAGE);
                let body = input.body(&mut client, &header).await?;
                input.by = None;
                match body.and_then(|body| Ok((header.version()?, body))) {
                    Err(refusal) => Err(refusal),
                    Ok((known, body)) => {
                        version = Some(known);
                        let permit = Permit(client.budget().clone());
                        let engine = engine.clone();
                        let answer;
                        (guest, answer) = tokio::task::spawn_blocking(move || {
                            let kept = 2 * body.len();
                            let answer = header.open(body, kept).and_then(|message| {
                                engine.keyspaces_answer(&mut guest, &permit, &message)
                            });
                            (guest, answer)
                        })
                        .await
                        .map_err(io::Error::other)?;
                        answer
                    }
                }
            }
        };
        if client.budget().closed() {
            return Ok(());
        }
        let stream = header.stream;
        let ends = answer.as_ref().is_err_and(Refusal::ends);
        let bytes = frame::write(version, stream, answer.as_ref());
        send(&mut client, &bytes).await?;
        if ends {
            return Ok(());
        }
        client.budget().holds(0);
    }
}
