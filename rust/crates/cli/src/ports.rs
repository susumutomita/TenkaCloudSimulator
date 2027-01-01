//! Non-HTTP catalog endpoints live on IPv4 loopback. Register a verifier
//! before reconciling resources, and drain all clients on simulator shutdown.
pub mod budget;
mod client;
mod docdb;
mod keyspaces;
#[cfg(test)]
mod tests;
mod tls;
use anyhow::Result;
use budget::{Budget, Port};
pub use client::{Client, Identities, Identity, Signature};
use openssl::ssl::SslAcceptor;
use tenka_simulator::catalog_ports::Reservations;
mod redis;
mod runtime;
use std::{
    collections::{BTreeMap, BTreeSet},
    net::Ipv4Addr,
    sync::Arc,
    time::Duration,
};
use tenka_simulator::catalog_ports::{self as store, Open};
use tokio::{
    net::TcpListener,
    sync::watch,
    task::{JoinHandle, JoinSet},
};

pub trait Serve: Send + Sync {
    fn serve(&self, client: Client) -> std::pin::Pin<Box<dyn Future<Output = ()> + Send>>;
}
#[derive(Clone)]
pub struct Target {
    pub id: String,
    pub mode: String,
    pub view: Open,
    pub handler: Arc<dyn Serve>,
}

struct Listener {
    target: watch::Sender<Target>,
    port: Port,
    task: JoinHandle<()>,
}
impl Drop for Listener {
    fn drop(&mut self) {
        self.port.close()
    }
}

pub struct LocalPorts {
    directory: store::Directory,
    tls: Arc<SslAcceptor>,
    identities: Option<Arc<dyn Identities>>,
    budget: Budget,
    open: BTreeMap<String, Listener>,
}
impl LocalPorts {
    pub fn new(now: time::OffsetDateTime) -> Result<Self> {
        let (authority, tls) = tls::new(now)?;
        Ok(Self {
            directory: store::Directory {
                authority: authority.into(),
                endpoints: Default::default(),
            },
            tls: Arc::new(tls),
            identities: None,
            budget: Budget::default(),
            open: BTreeMap::new(),
        })
    }
    pub fn authority(&self) -> &[u8] {
        &self.directory.authority
    }
    pub fn directory(&self) -> store::Directory {
        self.directory.clone()
    }
    fn publish(&self) {
        *self
            .directory
            .endpoints
            .write()
            .unwrap_or_else(|e| e.into_inner()) = self.snapshot();
    }
    pub fn admit(&mut self, identities: Arc<dyn Identities>) {
        self.identities.get_or_insert(identities);
    }
    pub fn endpoint(&self, id: &str) -> Option<u16> {
        self.open.get(id).map(|l| l.target.borrow().view.number)
    }
    /// Copy before invoking the caller's IAM policy through store::open_ports.
    pub fn snapshot(&self) -> Vec<Open> {
        self.open
            .values()
            .map(|l| l.target.borrow().view.clone())
            .collect()
    }
    async fn close(&mut self, id: &str) {
        if let Some(mut listener) = self.open.remove(id) {
            listener.port.close();
            self.publish();
            let _ = (&mut listener.task).await;
        }
    }
    pub async fn shutdown(&mut self) {
        self.directory
            .endpoints
            .write()
            .unwrap_or_else(|e| e.into_inner())
            .clear();
        for l in self.open.values() {
            l.port.close();
        }
        for (_, mut listener) in std::mem::take(&mut self.open) {
            let _ = (&mut listener.task).await;
        }
        self.budget.drain().await;
    }
    /// A failed service enumeration must not retire any of its ports.
    pub async fn reconcile(
        &mut self,
        db: &impl Reservations,
        services: Vec<(String, Option<Vec<Target>>)>,
    ) {
        let Some(ids) = self.identities.clone() else {
            return;
        };
        let mut wanted = BTreeSet::new();
        for (service, targets) in services {
            let Some(targets) = targets else {
                for (id, l) in &self.open {
                    if l.target.borrow().view.service == service {
                        wanted.insert(id.clone());
                    }
                }
                continue;
            };
            for mut target in targets {
                wanted.insert(target.id.clone());
                if let Some(open) = self.open.get(&target.id) {
                    let same = {
                        let old = open.target.borrow();
                        target.view.number = old.view.number;
                        old.mode == target.mode && old.view.secure == target.view.secure
                    };
                    if same {
                        open.target.send_replace(target);
                        self.publish();
                        continue;
                    }
                    self.close(&target.id).await;
                }
                if self.open.len() < budget::MAX_OPEN {
                    // Failed binds or store writes will retry on the next tick.
                    let _ = self.listen(db, ids.clone(), target).await;
                }
            }
        }
        let retired = self
            .open
            .keys()
            .filter(|id| !wanted.contains(*id))
            .cloned()
            .collect::<Vec<_>>();
        for id in retired {
            self.close(&id).await;
            let _ = db.forget(&id);
        }
    }
    async fn listen(
        &mut self,
        db: &impl Reservations,
        ids: Arc<dyn Identities>,
        mut target: Target,
    ) -> Result<()> {
        let previous = db.saved(&target.id).map_err(|e| anyhow::anyhow!("{e}"))?;
        let number = u16::try_from(previous).unwrap_or(0);
        let listener = match TcpListener::bind((Ipv4Addr::LOCALHOST, number)).await {
            Err(_) if number != 0 => TcpListener::bind((Ipv4Addr::LOCALHOST, 0)).await?,
            other => other?,
        };
        target.view.number = listener.local_addr()?.port();
        let id = target.id.clone();
        db.remember(&id, previous, target.view.number)
            .map_err(|e| anyhow::anyhow!("{e}"))?;
        let (sender, receiver) = watch::channel(target);
        let port = self.budget.port();
        let task = tokio::spawn(accept(
            listener,
            receiver,
            port.clone(),
            ids,
            self.tls.clone(),
        ));
        self.open.insert(
            id,
            Listener {
                target: sender,
                port,
                task,
            },
        );
        self.publish();
        Ok(())
    }
}

async fn accept(
    listener: TcpListener,
    target: watch::Receiver<Target>,
    port: Port,
    ids: Arc<dyn Identities>,
    tls: Arc<SslAcceptor>,
) {
    let mut clients = JoinSet::new();
    loop {
        tokio::select! {
            biased;
            _=port.cancelled()=>break,
            Some(_)=clients.join_next()=>{},
            accepted=listener.accept()=>{
                let Ok((socket,_))=accepted else{
                    tokio::time::sleep(Duration::from_millis(100)).await;
                    continue;
                };
                if let Some(permit)=port.admit(){
                    let current=target.borrow().clone();
                    let ids=ids.clone();
                    let tls=tls.clone();
                    clients.spawn(async move{
                        let handler=current.handler.clone();
                        let run=async{
                            if let Ok(client)=Client::connect(socket,current.view,ids,tls,permit.clone()).await{
                                handler.serve(client).await;
                            }
                        };
                        tokio::select!{biased; _=permit.cancelled()=>{},_=run=>{}}
                    });
                }
            }
        }
    }
    drop(listener);
    while clients.join_next().await.is_some() {}
}
