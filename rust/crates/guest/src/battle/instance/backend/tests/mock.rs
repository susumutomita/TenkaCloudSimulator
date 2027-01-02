use super::*;
pub struct File {
    pub record: Record,
    pub discarded: AtomicBool,
}
impl Preparation for File {
    fn record(&self) -> &Record {
        &self.record
    }
    fn discard(&self) -> Result<()> {
        assert!(!self.discarded.swap(true, SeqCst));
        Ok(())
    }
}

#[derive(Default)]
pub struct Device {
    fault: &'static str,
    pub closed: AtomicBool,
    pub control_closed: AtomicBool,
    pub joins: AtomicUsize,
    pub entered: Context,
    pub stopped: Context,
}
impl Process for Device {
    fn close(&self) -> Result<()> {
        self.closed.store(true, SeqCst);
        self.stopped.cancel();
        ensure!(self.fault != "close", "failed to close");
        Ok(())
    }
    async fn wait_ready(&self, ctx: &Context) -> Result<()> {
        self.entered.cancel();
        if self.fault == "block" {
            ctx.cancelled().await;
        }
        ctx.check()?;
        ensure!(self.fault != "ready", "not ready");
        Ok(())
    }
    async fn wait_cleanup(&self, _: &Context) -> Result<()> {
        assert!(self.closed.load(SeqCst) && self.control_closed.load(SeqCst));
        self.joins.fetch_add(1, SeqCst);
        ensure!(self.fault != "close", "join failed");
        Ok(())
    }
}
impl Control for Device {
    async fn close(&self) -> Result<()> {
        self.control_closed.store(true, SeqCst);
        ensure!(self.fault != "close", "control close failed");
        Ok(())
    }
    async fn query_status(&self, _: &Context) -> Result<qmp::Status> {
        Ok(qmp::Status {
            running: self.fault == "running",
            state: if self.fault == "state" {
                "shutdown"
            } else {
                "paused"
            }
            .into(),
        })
    }
}
pub struct Mock {
    pub file: Arc<File>,
    pub device: Arc<Device>,
    pub launches: AtomicUsize,
    row: Mutex<Option<Intent>>,
    persisted: AtomicBool,
}
pub fn fixture(fault: &'static str) -> Arc<Mock> {
    Arc::new(Mock {
        file: Arc::new(File {
            discarded: false.into(),
            record: Record {
                intent: intent(Action::Acquire),
                lease: "issued".into(),
                version: 1,
                uuid: "id".into(),
                session_image_sha256: String::new(),
                base_sha256: String::new(),
                seed_sha256: String::new(),
            },
        }),
        device: Arc::new(Device {
            fault,
            ..Default::default()
        }),
        row: Mutex::default(),
        persisted: false.into(),
        launches: 0.into(),
    })
}
impl Provider for Mock {
    type Owner = &'static str;
    type Prepared = File;
    type Process = Device;
    type Control = Device;
    fn initialize(&self, owner: &&str) -> Result<()> {
        ensure!(*owner == "owner", LEASE);
        Ok(())
    }
    fn reserve(
        &self,
        ctx: &Context,
        _: &&str,
        prior: Option<&Intent>,
        next: &Intent,
        limit: usize,
    ) -> Result<()> {
        ctx.check()?;
        assert_eq!(limit, 1024);
        let mut slot = self.row.lock().unwrap();
        ensure!(slot.as_ref() == prior, LEASE);
        *slot = Some(next.clone());
        Ok(())
    }
    async fn prepare(&self, _: &Context, i: &Intent) -> Receipt<File> {
        assert_eq!(self.row.lock().unwrap().as_ref(), Some(i));
        (
            Some(self.file.clone()),
            (self.device.fault == "prepare").then(|| anyhow::anyhow!("prepare")),
        )
    }
    fn matches_nic(&self, _: &File) -> bool {
        self.device.fault != "nic"
    }
    fn persist_prepared(&self, _: &Context, _: &&str, i: &Intent, r: &Record) -> Result<()> {
        assert_eq!(i, &r.intent);
        assert_eq!(r, &self.file.record);
        ensure!(self.device.fault != "persist", LEASE);
        self.persisted.store(true, SeqCst);
        Ok(())
    }
    fn launch(&self, ctx: &Context, _: &File) -> Receipt<Device> {
        assert!(!ctx.is_cancelled() && self.persisted.load(SeqCst));
        self.launches.fetch_add(1, SeqCst);
        (
            Some(self.device.clone()),
            (self.device.fault == "launch").then(|| anyhow::anyhow!("launch")),
        )
    }
    async fn control(&self, _: &Context, _: &File) -> Receipt<Device> {
        (
            Some(self.device.clone()),
            (self.device.fault == "control").then(|| anyhow::anyhow!("control")),
        )
    }
}
