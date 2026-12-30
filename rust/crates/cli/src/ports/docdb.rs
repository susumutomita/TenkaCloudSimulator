//! Async DocumentDB framing on the shared local TLS and admission layer.
//! Packet bodies are charged before allocation. No database turn spans
//! a socket read or write, including a client that sends only part of a frame.
use super::{Client, Serve, Target};
use std::{io, pin::Pin, sync::Arc};
use tenka_simulator::{
    NativeHost, Simulator,
    catalog_docdb::frame::{self, Message, ProtocolError},
    docdb::{Endpoint, Session, Shared},
};
use tokio::sync::{OwnedSemaphorePermit, Semaphore};

type Engine = Simulator<NativeHost>;
const MONITORS: usize = 30;

#[derive(Clone)]
pub(super) struct Runtime {
    shared: Arc<Shared>,
    monitors: Arc<Semaphore>,
}
impl Default for Runtime {
    fn default() -> Self {
        Self {
            shared: Arc::new(Shared::default()),
            monitors: Arc::new(Semaphore::new(MONITORS)),
        }
    }
}
impl Runtime {
    pub(super) fn targets(&self, engine: &Arc<Engine>) -> (String, Option<Vec<Target>>) {
        let (title, endpoints) = engine.docdb_targets();
        let targets = endpoints.map(|list| {
            list.into_iter()
                .map(|endpoint| Target {
                    id: endpoint.id.clone(),
                    mode: endpoint.mode.clone(),
                    view: endpoint.view.clone(),
                    handler: Arc::new(Listener {
                        engine: engine.clone(),
                        endpoint: Arc::new(endpoint),
                        runtime: self.clone(),
                    }),
                })
                .collect()
        });
        (title, targets)
    }
}
struct Listener {
    engine: Arc<Engine>,
    endpoint: Arc<Endpoint>,
    runtime: Runtime,
}
impl Serve for Listener {
    fn serve(&self, client: Client) -> Pin<Box<dyn Future<Output = ()> + Send>> {
        let session = Session::new(
            self.endpoint.clone(),
            self.runtime.shared.clone(),
            client.budget().number() as i32,
            client.endpoint.number,
        );
        let engine = self.engine.clone();
        let slots = self.runtime.monitors.clone();
        Box::pin(async move {
            let _ = serve(client, session, engine, slots).await;
        })
    }
}

// A greeting can request a longer idle deadline, never authenticated access.
// Exhausting the monitor pool leaves the ordinary sign-in deadline in force.
#[derive(Default)]
struct Monitor(Option<OwnedSemaphorePermit>);
impl Monitor {
    fn watch(&mut self, slots: &Arc<Semaphore>, watching: bool) {
        if !watching {
            self.0 = None
        } else if self.0.is_none() {
            self.0 = slots.clone().try_acquire_owned().ok()
        }
    }
}

struct Input {
    buffer: Vec<u8>,
    start: usize,
    end: usize,
}
impl Input {
    fn new() -> Self {
        Self {
            buffer: vec![0; 16 << 10],
            start: 0,
            end: 0,
        }
    }
    async fn exact(
        &mut self,
        c: &mut Client,
        watching: bool,
        mut out: &mut [u8],
    ) -> io::Result<()> {
        while !out.is_empty() {
            if self.start == self.end {
                self.start = 0;
                self.end = if watching {
                    c.read_monitor(&mut self.buffer).await?
                } else {
                    c.read(&mut self.buffer).await?
                };
                if self.end == 0 {
                    return Err(io::ErrorKind::UnexpectedEof.into());
                }
            }
            let n = out.len().min(self.end - self.start);
            out[..n].copy_from_slice(&self.buffer[self.start..self.start + n]);
            self.start += n;
            out = &mut out[n..];
        }
        Ok(())
    }
}

fn response(m: &Message, body: &[u8]) -> io::Result<Vec<u8>> {
    let mut out = Vec::new();
    if !m.silent {
        frame::reply(&mut out, m, body, 0)?
    }
    Ok(out)
}

fn refused(err: io::Error) -> io::Result<(Vec<u8>, bool)> {
    let Some(problem) = err
        .get_ref()
        .and_then(|e| e.downcast_ref::<ProtocolError>())
    else {
        return Err(err);
    };
    let bytes = frame::refusal(problem.error.clone());
    Ok((response(&problem.message, &bytes)?, problem.fatal))
}

async fn send(client: &mut Client, mut bytes: &[u8]) -> io::Result<()> {
    while !bytes.is_empty() {
        let n = client.write(bytes).await?;
        if n == 0 {
            return Err(io::ErrorKind::WriteZero.into());
        }
        bytes = &bytes[n..];
    }
    Ok(())
}

async fn serve(
    mut client: Client,
    mut session: Session,
    engine: Arc<Engine>,
    slots: Arc<Semaphore>,
) -> io::Result<()> {
    let mut input = Input::new();
    let mut monitor = Monitor::default();
    while !session.ended() {
        let watching = monitor.0.is_some();
        let mut header = [0; 16];
        input.exact(&mut client, watching, &mut header).await?;
        let permit = client.budget().clone();
        let signed = session.signed();
        let size = match frame::packet_size(&header, signed, |size| permit.holds(size)) {
            Ok(size) => size,
            Err(e) => return send(&mut client, &refused(e)?.0).await,
        };
        let mut bytes = vec![0; size];
        input.exact(&mut client, watching, &mut bytes).await?;
        // Keep both permits with the blocking task, even if shutdown
        // cancels the outer future during BSON decoding or a transaction.
        // Unsigned greetings stay out of the queue for signed commands.
        let mut turn = if signed {
            Some(permit.in_turn().await.map_err(io::Error::other)?)
        } else {
            None
        };
        let engine = engine.clone();
        let (out, close, hello);
        (session, out, close, hello) = tokio::task::spawn_blocking(move || {
            if permit.closed() {
                return Err(io::ErrorKind::Interrupted.into());
            }
            let decoded =
                frame::packet_from(header, bytes, signed).and_then(|packet| packet.decode());
            let (out, close, hello) = match decoded {
                Ok(m) => {
                    let result = engine.docdb_answer(
                        &mut session,
                        &m,
                        || {
                            if let Some(turn) = &mut turn {
                                turn.begin()
                            }
                        },
                        || permit.closed() || (signed && permit.spent()),
                        |n| permit.holds(n),
                    );
                    if !signed && session.signed() {
                        permit.sign_in()
                    }
                    let hello = result.is_ok()
                        && m.body.first().is_some_and(|(name, _)| {
                            matches!(name.as_str(), "hello" | "isMaster" | "ismaster")
                        });
                    let body = result.unwrap_or_else(frame::refusal);
                    (response(&m, &body)?, session.ended(), hello)
                }
                Err(e) => {
                    let (out, close) = refused(e)?;
                    (out, close, false)
                }
            };
            Ok::<_, io::Error>((session, out, close, hello))
        })
        .await
        .map_err(io::Error::other)??;
        if hello || session.signed() {
            monitor.watch(&slots, session.watching() && !session.signed());
        }
        send(&mut client, &out).await?;
        client.budget().holds(0);
        if close {
            break;
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn monitors_share_the_limit_and_release_on_sign_in_or_drop() {
        let slots = Arc::new(Semaphore::new(MONITORS));
        let mut clients: Vec<_> = (0..=MONITORS).map(|_| Monitor::default()).collect();
        for client in &mut clients {
            client.watch(&slots, true);
            client.watch(&slots, true);
        }
        assert!(clients[MONITORS - 1].0.is_some());
        assert!(clients[MONITORS].0.is_none());
        clients[0].watch(&slots, false);
        clients[MONITORS].watch(&slots, true);
        assert!(clients[MONITORS].0.is_some());
        drop(clients);
        assert_eq!(slots.available_permits(), MONITORS);
    }
    #[test]
    fn replies_echo_the_request_id_and_more_to_come_suppresses_output() {
        let mut m = Message {
            id: 19,
            ..Message::default()
        };
        let body = [5, 0, 0, 0, 0];
        let out = response(&m, &body).unwrap();
        assert_eq!(&out[4..8], &0i32.to_le_bytes());
        assert_eq!(&out[8..12], &19i32.to_le_bytes());
        assert_eq!(&out[21..], body);
        m.silent = true;
        assert!(response(&m, &body).unwrap().is_empty());
    }
}
