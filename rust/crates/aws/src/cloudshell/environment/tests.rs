use super::*;
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering::SeqCst};
use tokio::time::advance;

struct Participant {
    name: String,
    allow: AtomicBool,
    sign: AtomicBool,
    issued: AtomicUsize,
}
impl Participant {
    fn new(name: &str) -> Arc<Self> {
        Arc::new(Self {
            name: name.into(),
            allow: true.into(),
            sign: true.into(),
            issued: 0.into(),
        })
    }
    fn visit(self: &Arc<Self>) -> Visit {
        Visit::bind(
            &Context::default(),
            self.clone(),
            "us-east-1",
            Arc::new(Context::default()),
        )
        .unwrap()
    }
}
impl Identity for Participant {
    fn arn(&self) -> &str {
        &self.name
    }
    fn user_id(&self) -> &str {
        &self.name
    }
    fn role(&self) -> &str {
        &self.name
    }
    fn snapshot(&self, _: &Context) -> Result<Policy> {
        let allow = self.allow.load(SeqCst);
        let sign = self.sign.load(SeqCst);
        Ok(Box::new(move |action, resource, user| {
            assert!(!user.is_empty());
            if action == "cloudshell:CreateEnvironment" {
                assert_eq!(resource, "*");
            } else {
                assert!(
                    resource.starts_with("arn:aws:cloudshell:us-east-1:000000000000:environment/")
                );
            }
            allow && (sign || action != PUT)
        }))
    }
    fn issue(&self, _: &Context, alive: &Context, machine: &Context) -> Result<String> {
        assert!(!alive.is_cancelled() && !machine.is_cancelled());
        Ok(format!("synthetic-{}", self.issued.fetch_add(1, SeqCst)))
    }
}
pub(in crate::cloudshell) fn testing(name: &str) -> Visit {
    Participant::new(name).visit()
}

#[derive(Default)]
struct Fixture {
    active: AtomicUsize,
    fail: AtomicBool,
    hold: AtomicBool,
    retries: AtomicUsize,
    role: Mutex<Option<Role>>,
    end: Context,
}
struct Device(Arc<Fixture>);
impl Machines for Arc<Fixture> {
    fn launch<'a>(&'a self, ctx: &'a Context, _: &'a str, role: Role) -> Launching<'a> {
        Box::pin(async move {
            assert_eq!(self.active.fetch_add(1, SeqCst), 0);
            *self.role.lock().unwrap() = Some(role);
            if self.hold.load(SeqCst) {
                ctx.cancelled().await;
            }
            let error = (self.fail.load(SeqCst) || ctx.is_cancelled()).then_some(Error::NotRunning);
            let machine: Arc<dyn Machine> = Arc::new(Device(self.clone()));
            (Some(machine), error)
        })
    }
}
impl Machine for Device {
    fn ended(&self) -> &Context {
        &self.0.end
    }
    fn open<'a>(&'a self, _: &'a Context, _: u16, _: u16) -> Pending<'a, Arc<Driver>> {
        unreachable!()
    }
    fn stop<'a>(&'a self, _: &'a Context) -> Pending<'a, ()> {
        Box::pin(async move {
            if self
                .0
                .retries
                .try_update(SeqCst, SeqCst, |n| n.checked_sub(1))
                .is_ok()
            {
                return Err(Error::Busy);
            }
            assert_eq!(self.0.active.fetch_sub(1, SeqCst), 1);
            Ok(())
        })
    }
}

fn fixture() -> (CloudShell, Arc<Fixture>, Context) {
    let f = Arc::new(Fixture::default());
    (
        CloudShell::new(Context::default(), Arc::new(f.clone())),
        f,
        Context::default(),
    )
}
async fn settle() {
    for _ in 0..5 {
        tokio::task::yield_now().await;
    }
}
#[tokio::test(start_paused = true)]
async fn same_participant_only_and_live_policy() -> Result<()> {
    let (s, f, c) = fixture();
    let user = Participant::new("first");
    let v = user.visit();
    let other = testing("other");
    assert!(matches!(s.attaching(&c, &v), Err(Error::NotRunning)));
    let start = s.open(&c, &v)?;
    assert_eq!(start.status, CREATING);
    assert!(start.signed_in);
    assert!(!serde_json::to_string(&start).unwrap().contains("Reason"));
    assert!(matches!(s.open(&c, &other), Err(Error::Busy)));
    settle().await;
    assert_eq!(s.status(&c, &v)?.status, RUNNING);
    assert_eq!(s.status(&c, &other)?.status, SUSPENDED);
    assert!(matches!(s.attaching(&c, &other), Err(Error::NotRunning)));
    let role = f.role.lock().unwrap().clone().unwrap();
    let path = format!("{PATH}/first");
    assert_eq!(role.answer(&c, PATH)?.as_deref(), Some("first"));
    assert_eq!(role.answer(&c, &path)?.as_deref(), Some("synthetic-0"));
    assert_eq!(role.answer(&c, &path)?.as_deref(), Some("synthetic-0"));
    assert!(role.answer(&c, &format!("{PATH}/other"))?.is_none());
    let newer = user.visit();
    assert_eq!(s.open(&c, &newer)?.environment_id, start.environment_id);
    assert_eq!(role.answer(&c, &path)?.as_deref(), Some("synthetic-1"));
    newer.alive.cancel();
    assert_eq!(role.answer(&c, &path)?.as_deref(), Some("synthetic-0"));
    user.sign.store(false, SeqCst);
    assert!(!s.open(&c, &v)?.signed_in);
    assert!(role.answer(&c, &path)?.is_none());
    user.allow.store(false, SeqCst);
    assert!(matches!(s.stop(&c, &v), Err(Error::Denied(_))));
    assert!(matches!(s.attaching(&c, &v), Err(Error::Denied(_))));
    v.alive.cancel();
    assert!(matches!(s.status(&c, &v), Err(Error::Visit)));
    advance(RETURN).await;
    assert_eq!(s.open(&c, &other)?.status, SUSPENDING);
    settle().await;
    assert_eq!(f.active.load(SeqCst), 0);
    s.open(&c, &other)?;
    settle().await;
    assert!(role.answer(&c, &path)?.is_none());
    s.shutdown(&c).await?;
    assert_eq!(f.active.load(SeqCst), 0);
    Ok(())
}
#[tokio::test(start_paused = true)]
async fn failed_launch_and_all_stop_reasons_wait_for_cleanup() -> Result<()> {
    for reason in ["requested", "idle", "failed", "ended"] {
        let (s, f, c) = fixture();
        let v = testing("person");
        f.fail.store(reason == "failed", SeqCst);
        f.retries.store(2, SeqCst);
        s.open(&c, &v)?;
        settle().await;
        match reason {
            "requested" => {
                s.stop(&c, &v)?;
            }
            "idle" => {
                advance(IDLE).await;
            }
            "ended" => f.end.cancel(),
            _ => {}
        }
        settle().await;
        let state = s.status(&c, &v)?;
        assert_eq!(state.status, SUSPENDING);
        assert_eq!(state.reason, reason);
        assert_eq!(s.open(&c, &testing("other"))?.status, SUSPENDING);
        for _ in 0..2 {
            advance(RETRY).await;
            settle().await;
        }
        assert_eq!(
            s.status(&c, &v)?.status,
            if reason == "failed" {
                FAILED
            } else {
                SUSPENDED
            }
        );
        assert_eq!(f.active.load(SeqCst), 0);
        s.shutdown(&c).await?;
    }
    Ok(())
}
#[tokio::test(start_paused = true)]
async fn shutdown_blocks_new_launch_and_reports_incomplete_stop() -> Result<()> {
    let (s, f, c) = fixture();
    let v = testing("owner");
    f.hold.store(true, SeqCst);
    f.retries.store(1, SeqCst);
    s.open(&c, &v)?;
    settle().await;
    let limit = c.child(Instant::now() + Duration::from_secs(1));
    assert!(s.shutdown(&limit).await.is_err());
    assert!(matches!(s.open(&c, &v), Err(Error::NotRunning)));
    s.shutdown(&c).await?;
    assert_eq!(f.active.load(SeqCst), 0);
    Ok(())
}

#[tokio::test(start_paused = true)]
async fn creation_deadline_releases_partial_machine_and_first_reason_stays() -> Result<()> {
    let (s, f, c) = fixture();
    let v = testing("participant");
    f.hold.store(true, SeqCst);
    s.open(&c, &v)?;
    settle().await;
    advance(Duration::from_secs(299)).await;
    settle().await;
    assert_eq!(s.status(&c, &v)?.status, CREATING);
    assert_eq!(f.active.load(SeqCst), 1);
    advance(Duration::from_secs(1)).await;
    settle().await;
    let stopped = s.stop(&c, &v)?;
    assert_eq!(stopped.status, FAILED);
    assert_eq!(stopped.reason, "failed");
    assert_eq!(f.active.load(SeqCst), 0);
    s.shutdown(&c).await
}

#[test]
fn exact_status_and_denial_without_a_machine() -> Result<()> {
    let (s, f, c) = fixture();
    let user = Participant::new("first");
    let v = user.visit();
    let view = s.status(&c, &v)?;
    assert_eq!(
        serde_json::to_string(&view).unwrap(),
        r#"{"EnvironmentId":"1cdd593d-9f78-0ebc-0339-da535ba50551","Region":"us-east-1","Status":"SUSPENDED","SignedIn":true}"#
    );
    user.allow.store(false, SeqCst);
    assert_eq!(
        s.open(&c, &v).unwrap_err().to_string(),
        "User: first is not authorized to perform: cloudshell:CreateEnvironment on resource: *"
    );
    assert_eq!(
        s.status(&c, &v).unwrap_err().to_string(),
        "User: first is not authorized to perform: cloudshell:GetEnvironmentStatus on resource: arn:aws:cloudshell:us-east-1:000000000000:environment/1cdd593d-9f78-0ebc-0339-da535ba50551"
    );
    assert_eq!(f.active.load(SeqCst), 0);
    Ok(())
}
