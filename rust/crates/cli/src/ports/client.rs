//! Protocol adapters authenticate local clients and recheck the identity for
//! each command. The connection never stores the presented password.
use super::{Open, SslAcceptor, budget};
use openssl::ssl::Ssl;
use std::{io, pin::Pin, sync::Arc};
use tokio::{
    io::{AsyncRead, AsyncReadExt, AsyncWrite, AsyncWriteExt},
    net::TcpStream,
    time::{Instant, sleep_until},
};
use tokio_openssl::SslStream;

async fn timeout_at<T>(at: Instant, io: impl Future<Output = T>) -> io::Result<T> {
    if Instant::now() >= at {
        return Err(io::ErrorKind::TimedOut.into());
    }
    tokio::select! {biased;
        _=sleep_until(at)=>Err(io::ErrorKind::TimedOut.into()),
        result=io=>Ok(result),
    }
}

pub trait Identity: Send + Sync {
    fn live_principal(&self) -> Option<String>;
}
pub use tenka_simulator::PortSignature as Signature;
type Verified = Arc<dyn Identity>;
pub trait Identities: Send + Sync {
    fn token(&self, token: &[u8]) -> Option<Verified>;
    fn key(&self, id: &str, password: &[u8]) -> Option<Verified>;
    fn signed(&self, signature: Signature<'_>) -> Option<Verified>;
}

trait Stream: AsyncRead + AsyncWrite + Unpin + Send {}
impl<T: AsyncRead + AsyncWrite + Unpin + Send> Stream for T {}
pub struct Client {
    stream: Box<dyn Stream>,
    pub endpoint: Open,
    ids: Arc<dyn Identities>,
    identity: Option<Verified>,
    permit: budget::Client,
}
impl Client {
    pub(super) async fn connect(
        socket: TcpStream,
        endpoint: Open,
        ids: Arc<dyn Identities>,
        tls: Arc<SslAcceptor>,
        permit: budget::Client,
    ) -> anyhow::Result<Self> {
        let stream: Box<dyn Stream> = if endpoint.secure {
            let mut stream = SslStream::new(Ssl::new(tls.context())?, socket)?;
            timeout_at(permit.sign_in_by(), Pin::new(&mut stream).accept()).await??;
            Box::new(stream)
        } else {
            Box::new(socket)
        };
        Ok(Self {
            stream,
            endpoint,
            ids,
            identity: None,
            permit,
        })
    }
    pub fn password(&self, user: &str, password: &[u8]) -> Option<Verified> {
        if !user.starts_with("TCSIM") {
            return self.ids.token(password);
        }
        self.ids.key(user, password)
    }
    pub fn signed(&self, signature: Signature<'_>) -> Option<Verified> {
        self.ids.signed(signature)
    }
    pub fn sign_in(&mut self, verified: Verified) {
        self.identity = Some(verified);
        self.permit.sign_in();
    }
    pub fn caller(&self) -> Option<String> {
        self.identity.as_ref()?.live_principal()
    }
    pub fn budget(&self) -> &budget::Client {
        &self.permit
    }
    pub async fn read(&mut self, buf: &mut [u8]) -> io::Result<usize> {
        timeout_at(self.permit.read_deadline(), self.stream.read(buf)).await?
    }
    // Only an admitted DocumentDB monitor may extend unsigned reads.
    pub(super) async fn read_monitor(&mut self, buf: &mut [u8]) -> io::Result<usize> {
        timeout_at(
            Instant::now() + std::time::Duration::from_secs(90),
            self.stream.read(buf),
        )
        .await?
    }
    /// Read while the rest of a message has to arrive at a time.
    pub(super) async fn read_by(&mut self, at: Instant, buf: &mut [u8]) -> io::Result<usize> {
        timeout_at(at, self.stream.read(buf)).await?
    }
    pub async fn write(&mut self, buf: &[u8]) -> io::Result<usize> {
        timeout_at(self.permit.write_deadline(), self.stream.write(buf)).await?
    }
}
#[tokio::test]
async fn expired_deadline_precedes_ready_data() {
    let err = timeout_at(Instant::now(), async { 123 }).await.unwrap_err();
    assert_eq!(err.kind(), io::ErrorKind::TimedOut);
}
