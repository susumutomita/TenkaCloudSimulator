use super::*;
use std::{
    io,
    sync::atomic::{AtomicUsize, Ordering},
};

const PATH: &str = "/fixed/private/qga.sock";
#[derive(Debug)]
struct Memory {
    closes: Arc<AtomicUsize>,
    uncertain: bool,
}
impl Close for Memory {
    fn close(&self) -> super::super::Result<()> {
        assert_eq!(self.closes.fetch_add(1, Ordering::SeqCst), 0);
        if self.uncertain {
            Err(Error::Closed)
        } else {
            Ok(())
        }
    }
}

#[derive(Default)]
struct Mock {
    mode: &'static str,
    dials: usize,
    handshakes: usize,
    pauses: usize,
    deadline: Option<Instant>,
    transports: Vec<Arc<AtomicUsize>>,
}
fn refused() -> Error {
    io::Error::from(io::ErrorKind::ConnectionRefused).into()
}
impl Ops for Mock {
    type Transport = Memory;
    type Client = Tracked<Memory>;
    async fn dial(&mut self, ctx: &Context, path: &str) -> Attempt<Memory> {
        self.dials += 1;
        assert_eq!(path, PATH);
        assert_eq!(ctx.deadline(), self.deadline);
        match self.mode {
            "permission" => {
                return (
                    None,
                    Some(io::Error::from(io::ErrorKind::PermissionDenied).into()),
                );
            }
            "busy" | "refused" | "busy-cancel" => return (None, Some(refused())),
            "busy-ready" if self.dials <= 2 => return (None, Some(refused())),
            "busy-mixed" if self.dials != 2 => return (None, Some(refused())),
            "empty" => return (None, None),
            _ => {}
        }
        let closes = Arc::new(AtomicUsize::new(0));
        self.transports.push(closes.clone());
        (
            Some(Memory {
                closes,
                uncertain: self.mode == "uncertain",
            }),
            (self.mode == "partial-dial").then(refused),
        )
    }
    async fn handshake(&mut self, ctx: &Context, tr: Tracked<Memory>) -> Attempt<Self::Client> {
        assert_eq!(ctx.deadline(), self.deadline);
        self.handshakes += 1;
        match self.mode {
            "blocked" => return std::future::pending().await,
            "protocol" => return (None, Some(Error::Protocol)),
            "empty-handshake" => return (None, None),
            "cancel" => ctx.cancel(),
            "deadline" => tokio::time::advance(STARTUP_BUDGET).await,
            "busy-ready" => return (Some(tr), None),
            "timeout-ready" | "again" if self.handshakes == 2 => return (Some(tr), None),
            "again" => {
                return (
                    None,
                    Some(io::Error::from_raw_os_error(libc::EAGAIN).into()),
                );
            }
            "timeout-ready" => {
                return (None, Some(io::Error::from(io::ErrorKind::TimedOut).into()));
            }
            "partial-client" => return (Some(tr), Some(Error::Deadline)),
            "uncertain" => {
                assert!(tr.close().is_err());
            }
            _ => tr.close().unwrap(),
        }
        (None, Some(Error::Deadline))
    }
    async fn pause(&mut self, ctx: &Context) -> super::super::Result<()> {
        self.pauses += 1;
        if self.mode == "busy-cancel" {
            ctx.cancel();
        }
        ctx.check()
    }
    fn busy(&self, error: &Error) -> bool {
        self.mode != "refused"
            && matches!(error,Error::Io(e) if e.kind()==io::ErrorKind::ConnectionRefused)
    }
}

#[tokio::test(start_paused = true)]
async fn canonical_readiness_memory_only() {
    for mode in [
        "timeout-ready",
        "again",
        "exhaustion",
        "permission",
        "protocol",
        "cancel",
        "uncertain",
        "empty",
        "empty-handshake",
        "partial-dial",
        "partial-client",
        "deadline",
    ] {
        let root = Context::until(Instant::now() + Duration::from_secs(1));
        let mut ops = Mock {
            mode,
            deadline: root.deadline(),
            ..Mock::default()
        };
        let result = await_canonical(Some(&root), PATH, &mut ops).await;
        match (mode, result) {
            ("timeout-ready" | "again", Ok(client)) => client.close().unwrap(),
            (
                "uncertain",
                Err(Failure::UncertainClose {
                    transport, close, ..
                }),
            ) => {
                assert!(Arc::ptr_eq(&transport.close().unwrap_err(), &close));
            }
            (
                "partial-dial",
                Err(Failure::Dial {
                    transport: Some(tr),
                    ..
                }),
            ) => tr.close().unwrap(),
            ("partial-client", Err(Failure::Pending { client, .. })) => client.close().unwrap(),
            (
                "permission",
                Err(Failure::Dial {
                    transport: None, ..
                }),
            )
            | ("exhaustion" | "deadline", Err(Failure::Error(Error::Deadline)))
            | ("cancel", Err(Failure::Error(Error::Cancelled)))
            | ("protocol", Err(Failure::Lease(Some(Error::Protocol))))
            | ("empty" | "empty-handshake", Err(Failure::Lease(None))) => {}
            (name, result) => panic!("{name}: {result:?}"),
        }
        assert_eq!(
            ops.dials,
            match mode {
                "timeout-ready" | "again" => 2,
                "exhaustion" => MAX_HANDSHAKES,
                _ => 1,
            }
        );
        assert_eq!(ops.pauses, ops.dials - 1);
        for closes in ops.transports {
            assert_eq!(closes.load(Ordering::SeqCst), 1);
        }
    }
}

#[tokio::test(start_paused = true)]
async fn only_full_queue_retries_never_reset() {
    for (mode, dials, handshakes, pauses) in [
        ("busy-ready", 3, 1, 2),
        ("busy", MAX_BUSY_DIALS + 1, 0, MAX_BUSY_DIALS),
        ("busy-mixed", MAX_BUSY_DIALS + 2, 1, MAX_BUSY_DIALS + 1),
        ("refused", 1, 0, 0),
        ("busy-cancel", 1, 0, 1),
    ] {
        let mut ops = Mock {
            mode,
            deadline: Some(Instant::now() + STARTUP_BUDGET),
            ..Mock::default()
        };
        match (
            mode,
            await_canonical(Some(&Context::default()), PATH, &mut ops).await,
        ) {
            ("busy-ready", Ok(client)) => client.close().unwrap(),
            ("busy-cancel", Err(Failure::Error(Error::Cancelled))) => {}
            (
                "busy" | "refused" | "busy-mixed",
                Err(Failure::Dial {
                    error: Error::Io(e),
                    ..
                }),
            ) => assert_eq!(e.kind(), io::ErrorKind::ConnectionRefused),
            (name, result) => panic!("{name}: {result:?}"),
        }
        assert_eq!(
            (ops.dials, ops.handshakes, ops.pauses),
            (dials, handshakes, pauses)
        );
    }
}

#[tokio::test(start_paused = true)]
async fn lifetime_precedes_dial() {
    let mut ops = Mock::default();
    let ctx = Context::default();
    ctx.cancel();
    assert!(matches!(
        await_canonical(None, PATH, &mut ops).await,
        Err(Failure::Lease(None))
    ));
    assert!(matches!(
        await_canonical(Some(&ctx), PATH, &mut ops).await,
        Err(Failure::Error(Error::Cancelled))
    ));
    assert_eq!(ops.dials, 0);
}

#[test]
fn mac_refusal_only() {
    assert_eq!(listener_busy(&refused()), cfg!(target_os = "macos"));
    for kind in [
        io::ErrorKind::NotFound,
        io::ErrorKind::PermissionDenied,
        io::ErrorKind::WouldBlock,
    ] {
        assert!(!listener_busy(&io::Error::from(kind).into()));
    }
    assert!(!listener_busy(&Error::Deadline));
}

#[tokio::test(start_paused = true)]
async fn dropped_handshake_releases_transport() {
    let mut ops = Mock {
        mode: "blocked",
        deadline: Some(Instant::now() + STARTUP_BUDGET),
        ..Mock::default()
    };
    let ctx = Context::default();
    tokio::select! {
        biased;
        _=await_canonical(Some(&ctx),PATH,&mut ops)=>panic!("unexpected completion"),
        _=std::future::ready(())=>()
    }
    assert!(!ctx.is_cancelled());
    assert_eq!(ops.transports[0].load(Ordering::SeqCst), 1);
}
