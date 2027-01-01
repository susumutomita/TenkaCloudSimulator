use super::*;
use tokio::io::{AsyncBufReadExt, AsyncReadExt, AsyncWriteExt, BufReader, DuplexStream, duplex};

pub struct Peer(BufReader<DuplexStream>);
impl Peer {
    pub async fn request(&mut self, method: &str) -> Value {
        let mut line = String::new();
        self.0.read_line(&mut line).await.unwrap();
        let req: Value = serde_json::from_str(&line).unwrap();
        assert_eq!(req["execute"], method);
        req
    }
    pub async fn respond(&mut self, req: Value, ret: Value) {
        let reply = json!({"id":req["id"],"return":ret});
        self.0
            .get_mut()
            .write_all(format!("{reply}\n").as_bytes())
            .await
            .unwrap();
    }
}
#[derive(Default, Clone)]
pub struct Rows(pub BTreeMap<String, Observed>);
impl Journal for Rows {
    fn intent(&self, token: &str) -> Result<Option<Intent>> {
        Ok(self.0.get(token).map(|o| o.intent.clone()))
    }
    fn read(&self, token: &str) -> Result<(Intent, Observed)> {
        let row = self.0.get(token).context("missing")?;
        Ok((row.intent.clone(), row.clone()))
    }
    fn insert_bounded(&mut self, initial: &Observed, limit: usize) -> Result<()> {
        assert_eq!(limit, 1024);
        ensure!(
            self.0.len() < limit && !self.0.contains_key(&initial.intent.token),
            UNKNOWN
        );
        self.0.insert(initial.intent.token.clone(), initial.clone());
        Ok(())
    }
    fn update_if_current(&mut self, old: &Observed, next: &Observed) -> Result<()> {
        let row = self.0.get_mut(&old.intent.token).unwrap();
        ensure!(row == old, UNKNOWN);
        *row = next.clone();
        Ok(())
    }
}
pub struct ProviderMock {
    pub rows: Mutex<Rows>,
    pub owner: Arc<Owner>,
    pub revoked: Context,
    pub entered: Context,
    pub gate: Context,
    pub blocked: AtomicBool,
    pub reject: AtomicBool,
}
impl Provider for ProviderMock {
    type Lease = String;
    fn now_ms(&self) -> i64 {
        1000
    }
    fn admitted(&self, _: &Context, i: &Intent) -> Result<String> {
        ensure!(i.lease == "fixture" && !self.reject.load(SeqCst), INVALID);
        Ok(i.lease.clone())
    }
    async fn target(&self, _: &Context, lease: &String) -> Result<Arc<Owner>> {
        assert_eq!(lease, "fixture");
        assert!(self.rows.try_lock().is_ok());
        self.entered.cancel();
        if self.blocked.load(SeqCst) {
            self.gate.cancelled().await;
        }
        Ok(self.owner.clone())
    }
    fn transaction<T>(
        &self,
        ctx: &Context,
        f: impl FnOnce(&mut dyn Journal) -> Result<T>,
    ) -> Result<T> {
        ctx.check()?;
        let mut rows = self.rows.lock().unwrap();
        let mut next = rows.clone();
        let out = f(&mut next)?;
        *rows = next;
        Ok(out)
    }
}
pub async fn setup() -> (Arc<Backend<ProviderMock>>, Arc<ProviderMock>, Peer) {
    let (stream, remote) = duplex(32768);
    let mut peer = Peer(BufReader::new(remote));
    let lifetime = Context::until(Instant::now() + Duration::from_secs(90));
    let (client, ()) = tokio::join!(
        qga::Client::new(&lifetime, stream, Default::default(), |b| {
            *b = 7i64.to_be_bytes();
            Ok(())
        }),
        async {
            assert_eq!(peer.0.read_u8().await.unwrap(), 255);
            let req = peer.request("guest-sync-delimited").await;
            let id = req["arguments"]["id"].clone();
            peer.0.get_mut().write_all(&[255]).await.unwrap();
            peer.respond(req, id).await;
        }
    );
    let revoked = Context::default();
    let (flag, signal) = (revoked.clone(), revoked.clone());
    let owner = Owner::new(
        lifetime,
        client.unwrap(),
        move || !flag.is_cancelled(),
        move |_| signal.cancel(),
    );
    let p = Arc::new(ProviderMock {
        owner,
        rows: Mutex::default(),
        revoked,
        entered: Context::default(),
        gate: Context::default(),
        blocked: false.into(),
        reject: false.into(),
    });
    (Arc::new(Backend::new(p.clone())), p, peer)
}
