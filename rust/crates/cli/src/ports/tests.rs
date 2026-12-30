use super::*;
use openssl::{
    ssl::{SslConnector, SslMethod},
    x509::X509,
};
use rusqlite::Connection;
use std::{
    pin::Pin,
    sync::atomic::{AtomicBool, Ordering},
};
use tokio::{
    io::{AsyncReadExt, AsyncWriteExt},
    net::TcpStream,
};
struct Directory(Arc<AtomicBool>);
impl Identity for Directory {
    fn live_principal(&self) -> Option<String> {
        self.0
            .load(Ordering::Acquire)
            .then(|| "simulator-reader".into())
    }
}
impl Identities for Directory {
    fn token(&self, token: &[u8]) -> Option<Arc<dyn Identity>> {
        (token == b"local-test").then(|| Arc::new(Self(self.0.clone())) as Arc<dyn Identity>)
    }
    fn key(&self, id: &str, password: &[u8]) -> Option<Arc<dyn Identity>> {
        if id != "TCSIM_TEST" || password != b"synthetic" {
            return None;
        }
        self.token(b"local-test")
    }
    fn signed(&self, _: Signature<'_>) -> Option<Arc<dyn Identity>> {
        None
    }
}
struct Probe;
impl Serve for Probe {
    fn serve(&self, mut c: Client) -> Pin<Box<dyn Future<Output = ()> + Send>> {
        Box::pin(async move {
            assert!(c.caller().is_none());
            assert!(c.password("TCSIM_TEST", b"local-test").is_none());
            assert!(c.password("TCSIM_TEST", b"synthetic").is_some());
            assert!(c.password("TCSIM_BAD", b"local-test").is_none());
            let mut bytes = [0; 10];
            let mut n = 0;
            while n < bytes.len() {
                let Ok(count) = c.read(&mut bytes[n..]).await else {
                    return;
                };
                if count == 0 {
                    return;
                }
                n += count;
            }
            let Some(id) = c.password("reader", &bytes) else {
                return;
            };
            c.sign_in(id);
            if c.caller().as_deref() != Some("simulator-reader") {
                return;
            }
            c.write(b"1").await.unwrap();
            if c.read(&mut bytes).await.is_ok() && c.caller().is_some() {
                let _ = c.write(b"2").await;
            }
        })
    }
}
fn desired(secure: bool) -> Vec<(String, Option<Vec<Target>>)> {
    vec![(
        "Service".into(),
        Some(vec![Target {
            id: "one".into(),
            mode: "test".into(),
            handler: Arc::new(Probe),
            view: Open {
                id: "test".into(),
                service: "Service".into(),
                protocol: "test".into(),
                number: 0,
                resource: "local".into(),
                region: "us-east-1".into(),
                action: "test:Read".into(),
                secure,
            },
        }]),
    )]
}
#[tokio::test]
async fn admitted_listener_tracks_lifetime_and_verifies_loopback_tls() -> Result<()> {
    tokio::time::timeout(Duration::from_secs(8), lifecycle()).await?
}
async fn lifecycle() -> Result<()> {
    let db = Connection::open_in_memory()?;
    db.execute_batch(
        "CREATE TABLE aws_catalog_ports(target TEXT PRIMARY KEY, port INTEGER NOT NULL)",
    )?;
    let mut host = LocalPorts::new(time::OffsetDateTime::now_utc())?;
    let live = Arc::new(AtomicBool::new(true));
    host.reconcile(&db, desired(false)).await;
    assert_eq!(host.endpoint("one"), None);
    host.admit(Arc::new(Directory(live.clone())));
    host.reconcile(&db, desired(false)).await;
    let port = host.endpoint("one").unwrap();
    let mut raw = TcpStream::connect((Ipv4Addr::LOCALHOST, port)).await?;
    raw.write_all(b"local-test").await?;
    assert_eq!(raw.read_u8().await?, b'1');
    host.reconcile(&db, vec![("Service".into(), None)]).await;
    assert_eq!(host.endpoint("one"), Some(port));
    host.reconcile(&db, desired(true)).await;
    assert!(raw.read_u8().await.is_err());
    assert_eq!(host.endpoint("one"), Some(port));
    let mut connector = SslConnector::builder(SslMethod::tls_client())?;
    connector
        .cert_store_mut()
        .add_cert(X509::from_pem(host.authority())?)?;
    let ssl = connector.build().configure()?.into_ssl("127.0.0.1")?;
    let socket = TcpStream::connect((Ipv4Addr::LOCALHOST, port)).await?;
    let mut stream = tokio_openssl::SslStream::new(ssl, socket)?;
    Pin::new(&mut stream).connect().await?;
    stream.write_all(b"local-test").await?;
    assert_eq!(stream.read_u8().await?, b'1');
    live.store(false, Ordering::Release);
    stream.write_all(b"?").await?;
    assert!(stream.read_u8().await.is_err());
    host.shutdown().await;
    assert_eq!(store::saved(&db, "one").unwrap(), i64::from(port));
    host.reconcile(&db, desired(false)).await;
    assert_eq!(host.endpoint("one"), Some(port));
    let mut client = TcpStream::connect((Ipv4Addr::LOCALHOST, port)).await?;
    host.reconcile(&db, vec![]).await;
    assert!(client.read_u8().await.is_err());
    assert_eq!(store::saved(&db, "one").unwrap(), 0);
    assert_eq!(host.budget.counts().clients, 0);
    Ok(())
}

#[tokio::test]
async fn shutdown_waits_for_the_last_store_turn() -> Result<()> {
    let mut host = LocalPorts::new(time::OffsetDateTime::now_utc())?;
    let port = host.budget.port();
    let client = port.admit().unwrap();
    let mut turn = client.in_turn().await.unwrap();
    turn.begin();
    port.close();
    let wait = host.shutdown();
    tokio::pin!(wait);
    tokio::select! {biased;
        _=&mut wait=>panic!("returned while a transaction was active"),
        _=tokio::task::yield_now()=>{}
    }
    drop(turn);
    wait.await;
    Ok(())
}

#[tokio::test]
async fn runtime_lists_and_retires_a_registered_service() -> Result<()> {
    use tenka_simulator::{NativeHost, Simulator, schema};
    let mut ports = LocalPorts::new(time::OffsetDateTime::now_utc())?;
    let directory = ports.directory();
    let host = NativeHost::default();
    let db = schema::memory(&Default::default(), &host).unwrap();
    let sim = Arc::new(
        Simulator::new(host, &"x".repeat(40), db)
            .unwrap()
            .with_local_ports(Some(directory.clone())),
    );
    let (shutdown, closing) = watch::channel(false);
    let engine = sim.clone();
    let task = tokio::spawn(async move {
        ports
            .run_bindings(engine, closing, &[|_| desired(false).remove(0)])
            .await;
    });
    let number = tokio::time::timeout(Duration::from_secs(5), async {
        loop {
            if let Some(port) = directory.endpoints.read().unwrap().first() {
                break port.number;
            }
            tokio::time::sleep(Duration::from_millis(10)).await;
        }
    })
    .await?;
    assert_eq!(sim.saved("one").unwrap(), i64::from(number));
    let token = sim.port_token(&[b'x'; 40]).unwrap();
    assert_eq!(sim.port_live(&token).as_deref(), Some("simulator-admin"));
    let mut client = TcpStream::connect((Ipv4Addr::LOCALHOST, number)).await?;
    shutdown.send_replace(true);
    tokio::time::timeout(Duration::from_secs(2), task).await??;
    assert!(directory.endpoints.read().unwrap().is_empty());
    assert!(client.read_u8().await.is_err());
    assert_eq!(sim.saved("one").unwrap(), i64::from(number));
    Ok(())
}
