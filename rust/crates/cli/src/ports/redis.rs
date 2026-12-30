//! Local RESP connections. The simulator owns policy and persistence, while
//! the CLI supplies a connection lifetime, a fair transaction turn and I/O.
use super::{Client, Serve, Target, budget};
use std::{io, pin::Pin, sync::Arc};
use tenka_simulator::{
    NativeHost, Simulator,
    catalog_redis::{
        access::Access,
        node::Node,
        resp::{self, Reply},
        session::{Backend, Refusal, Session},
        store::{Tx, Watches},
    },
    redis::{Endpoint, Login},
};
use tokio::runtime::Handle;

mod stream;
#[cfg(test)]
mod tests;

type Engine = Simulator<NativeHost>;

pub(super) fn targets(
    engine: &Arc<Engine>,
    service: &str,
    watches: &Arc<Watches>,
) -> (String, Option<Vec<Target>>) {
    let (title, endpoints) = engine.redis_targets(service);
    let targets = endpoints.map(|list| {
        list.into_iter()
            .map(|endpoint| Target {
                id: endpoint.id.clone(),
                mode: endpoint.mode.clone(),
                view: endpoint.view.clone(),
                handler: Arc::new(Listener {
                    engine: engine.clone(),
                    endpoint: Arc::new(endpoint),
                    watches: watches.clone(),
                }),
            })
            .collect()
    });
    (title, targets)
}
struct Listener {
    engine: Arc<Engine>,
    endpoint: Arc<Endpoint>,
    watches: Arc<Watches>,
}
impl Serve for Listener {
    fn serve(&self, client: Client) -> Pin<Box<dyn Future<Output = ()> + Send>> {
        let node = Node {
            id: self.endpoint.owner.seq,
            engine: self.endpoint.engine.clone(),
            version: self.endpoint.version.clone(),
            port: client.endpoint.number,
            cluster: self.endpoint.cluster,
            secure: client.endpoint.secure,
        };
        let session = Session::new(node, client.budget().number(), self.watches.clone());
        let backend = Connection {
            engine: self.engine.clone(),
            endpoint: self.endpoint.clone(),
            permit: client.budget().clone(),
            login: None,
        };
        Box::pin(async move {
            let _ = serve(client, session, backend).await;
        })
    }
}

struct Connection {
    engine: Arc<Engine>,
    endpoint: Arc<Endpoint>,
    permit: budget::Client,
    login: Option<(Login, tokio::time::Instant)>,
}
impl Connection {
    // Called only inside spawn_blocking. Queue only the operations that
    // actually use the store. Cancellation wakes either permit acquisition.
    fn turn(&self) -> Result<budget::Turn, String> {
        Handle::current()
            .block_on(self.permit.in_turn())
            .map_err(|e| e.to_string())
    }
}
impl Backend for Connection {
    fn login(&mut self, user: &[u8], password: &[u8]) -> Result<String, String> {
        let mut turn = self.turn().map_err(|e| format!("WRONGPASS {e}"))?;
        let (login, started) = self.engine.redis_login(
            &self.endpoint,
            user,
            password,
            tokio::time::Instant::now,
            || turn.begin(),
        )?;
        let name = login.name().to_owned();
        self.login = Some((login, started));
        self.permit.sign_in();
        Ok(name)
    }
    fn expired(&self) -> bool {
        self.login
            .as_ref()
            .is_some_and(|(login, started)| login.expired(started.elapsed()))
    }
    fn holds(&self, bytes: usize) -> bool {
        self.permit.holds(bytes)
    }
    fn transaction(
        &self,
        db: i64,
        watches: &Watches,
        run: impl FnOnce(&mut Tx<'_>, &Access) -> Reply,
    ) -> Result<Reply, Refusal> {
        let (login, _) = self.login.as_ref().ok_or_else(|| Refusal {
            end: true,
            message: "NOAUTH Authentication required.".into(),
        })?;
        let mut turn = self
            .turn()
            .map_err(|message| Refusal { end: true, message })?;
        self.engine.redis_transaction(
            &self.endpoint,
            login,
            db,
            watches,
            || turn.begin(),
            || self.permit.spent(),
            run,
        )
    }
}

async fn serve(
    mut client: Client,
    mut session: Session,
    mut backend: Connection,
) -> io::Result<()> {
    let mut input = stream::Input::new();
    let mut output = stream::Output::default();
    while !session.ended {
        let args = match input.command(&mut client).await {
            Ok(args) if args.is_empty() => continue,
            Ok(args) => args,
            Err(e) if e.get_ref().is_some_and(|source| source.is::<resp::Error>()) => {
                let bytes = resp::encode(&resp::Error::Protocol.reply(), session.resp3)
                    .map_err(io::Error::other)?;
                output.write(&mut client, &bytes).await?;
                break;
            }
            Err(e) => return Err(e),
        };
        // Keep the admission and WATCH registration alive even if a port
        // closes while this task owns the transaction. Shutdown drains both.
        let parts;
        (session, backend, parts) = tokio::task::spawn_blocking(move || {
            if backend.permit.closed() {
                return Err(io::ErrorKind::Interrupted.into());
            }
            let reply = session.answer(&mut backend, args);
            let parts = match reply {
                Reply::Raw(parts) => parts,
                other => vec![resp::encode(&other, session.resp3).map_err(io::Error::other)?],
            };
            Ok::<_, io::Error>((session, backend, parts))
        })
        .await
        .map_err(io::Error::other)??;
        for part in parts {
            output.write(&mut client, &part).await?;
        }
        backend.permit.holds(session.kept);
        if input.empty() {
            output.flush(&mut client).await?
        }
    }
    output.flush(&mut client).await
}
