use super::*;
#[test]
fn shutdown_seals_lazy_runtime_and_cancels_an_active_program() {
    let unused = Runtime::default();
    unused.close();
    assert!(matches!(unused.native.get(), Some(None)));
    let runtime = Runtime::default();
    let native = runtime
        .native
        .get_or_init(|| Some(Native::new().unwrap()))
        .as_ref()
        .unwrap();
    let bundle = tenka_sim_python::package::Program {
        source: "import time; time.sleep(45)".into(),
        argv: Some(vec!["-c".into()]),
    }
    .invocation()
    .unwrap();
    let (sent, started) = mpsc::channel();
    #[expect(
        clippy::disallowed_methods,
        reason = "native shutdown while the interpreter holds a worker permit"
    )]
    std::thread::scope(|scope| {
        let running = scope.spawn(|| {
            native.run(Invocation {
                code: bundle.code,
                handler: bundle.handler,
                event: bundle.event,
                timeout: Duration::from_secs(60),
                begin: Some(Box::new(move || {
                    sent.send(()).unwrap();
                    Ok(())
                })),
                ..Default::default()
            })
        });
        started.recv_timeout(Duration::from_secs(10)).unwrap();
        runtime.close();
        assert_eq!(
            running.join().unwrap().unwrap().stopped,
            Some(Termination::Cancelled)
        );
    });
}

use std::{cell::Cell, sync::atomic::AtomicU64};
use tenka_sim_core::Task;

#[derive(Default)]
struct Clock(Cell<Duration>);
impl Host for Clock {
    fn unix_millis(&self) -> i64 {
        self.0.get().as_millis() as i64
    }
    fn elapsed(&self) -> Duration {
        self.0.get()
    }
    fn random(&self, buf: &mut [u8]) -> std::result::Result<(), String> {
        buf.fill(7);
        Ok(())
    }
    fn log(&self, _: &str) {}
    fn spawn(&self, _: Task) {
        panic!()
    }
    fn sleep(&self, _: Duration) -> Task {
        panic!()
    }
}

fn with_context(test: impl FnOnce(&Context<'_>, &Clock)) {
    let clock = Clock::default();
    let ctx = Context {
        runtime: &Runtime::default(),
        state: &Mutex::new(crate::schema::test_db().unwrap()),
        host: &clock,
        principal: "fixture",
        sequence: &AtomicU64::new(0),
        key: None,
        bound: false,
    };
    test(&ctx, &clock)
}

#[test]
#[expect(
    clippy::disallowed_methods,
    reason = "Proxy admission includes native initialization time"
)]
fn proxy_deadline_includes_setup_and_respects_the_callers_budget() {
    let start = Instant::now();
    let p = Proxy::new(start, None);
    assert!(!p.stopped(start + Duration::from_secs(28)));
    assert!(p.stopped(start + Duration::from_secs(29)));
    let p = Proxy::new(
        start,
        Some(Caller {
            deadline: start + Duration::from_secs(1),
            answer: Duration::ZERO,
            stop: &|| false,
        }),
    );
    assert!(p.stopped(start + Duration::from_secs(1)));
    with_context(|ctx, _| {
        let result = ctx.execute_proxy(
            &Function::default(),
            vec![],
            Some(Caller {
                deadline: start,
                answer: Duration::ZERO,
                stop: &|| false,
            }),
        );
        assert!(result.is_err());
        assert!(ctx.runtime.native.get().is_none());
    });
}

#[test]
#[expect(
    clippy::disallowed_methods,
    reason = "Proxy stop uses an independent monotonic transport deadline"
)]
fn nested_poll_observes_service_timeout_shutdown_and_delete() {
    with_context(|ctx, clock| {
        let req = callback::Request {
            reference: callback::Ref {
                stack_id: "arn:aws:cloudformation:us-east-1:000000000000:stack/Tower/57f2".into(),
                request_id: "r1".into(),
                invocation_id: "invocation-r1".into(),
            },
            request_type: "Create".into(),
            logical_id: "Seed".into(),
            physical_id: String::new(),
            deadline: 10_000_000_000,
        };
        let limit = Duration::from_secs(1);
        {
            let mut db = ctx.db().unwrap();
            let tx = db.transaction().unwrap();
            callback::issue(&tx, clock, req.clone()).unwrap();
            tx.commit().unwrap();
            callback::start(&db, clock, &req.reference, limit).unwrap();
        }
        let closing = Cell::new(false);
        let stop = || callback_stopped(ctx, &req, limit, Some(Duration::ZERO), &|| closing.get());
        let now = Instant::now();
        let proxy = Proxy::new(
            now,
            Some(Caller {
                answer: Duration::ZERO,
                deadline: now + Duration::from_secs(60),
                stop: &stop,
            }),
        );
        assert!(!proxy.stopped(now));
        closing.set(true);
        assert!(proxy.stopped(now));
        closing.set(false);
        clock.0.set(limit);
        assert!(proxy.stopped(now));
        clock.0.set(Duration::ZERO);
        let mut db = ctx.db().unwrap();
        let tx = db.transaction().unwrap();
        callback::cancel(&tx, clock, &req.reference).unwrap();
        tx.commit().unwrap();
        drop(db);
        assert!(proxy.stopped(now));
    });
}

#[test]
#[expect(
    clippy::disallowed_methods,
    reason = "Exercise a queued native nested permit without guest I/O"
)]
fn nested_slot_wait_polls_the_caller_before_admission() {
    with_context(|ctx, _| {
        let native = ctx.runner().unwrap();
        let bundle = tenka_sim_python::package::Program {
            source: "pass".into(),
            argv: Some(vec!["-c".into()]),
        }
        .invocation()
        .unwrap();
        let f = Function {
            name: "nested".into(),
            region: "us-east-1".into(),
            timeout: 10,
            code: bundle.code.clone(),
            handler: bundle.handler.clone(),
            ..Default::default()
        };
        let dest = Destination::new(ctx.host, "process", &f.region, &f.name, "v1", "").unwrap();
        let (signal, started) = mpsc::channel();
        let (release, wait) = mpsc::channel();
        let blocker = Invocation {
            nested: true,
            code: bundle.code,
            handler: bundle.handler,
            event: bundle.event,
            timeout: Duration::from_secs(10),
            begin: Some(Box::new(move || {
                signal.send(())?;
                wait.recv_timeout(Duration::from_secs(10))?;
                Err(std::io::Error::other("fixture released").into())
            })),
            ..Default::default()
        };
        std::thread::scope(|scope| {
            let holding = scope.spawn(move || native.run(blocker));
            started.recv_timeout(Duration::from_secs(5)).unwrap();
            let polled = Cell::new(false);
            let stop = || {
                polled.set(true);
                true
            };
            let now = Instant::now();
            let proxy = Proxy::new(
                now,
                Some(Caller {
                    answer: Duration::ZERO,
                    deadline: now + Duration::from_secs(10),
                    stop: &stop,
                }),
            );
            let result = run(
                ctx,
                native,
                &f,
                Owner::Function(&dest),
                b"{}".to_vec(),
                None,
                Some(proxy),
            );
            assert!(polled.get());
            assert!(result.is_err());
            release.send(()).unwrap();
            assert!(holding.join().unwrap().is_err());
        });
        ctx.runtime.close();
    });
}

#[test]
#[expect(
    clippy::disallowed_methods,
    reason = "Synthetic guest exchange requires a deadline"
)]
fn guest_api_absence_is_a_refusal_but_db_failure_is_transport_error() {
    with_context(|ctx, _| {
        let body=br#"{"service":"http","scheme":"https","port":443,"operation":"Connect","host":"1234567890.execute-api.us-east-1.amazonaws.com"}"#;
        let exchange = || {
            crate::apigateway::guest::exchange(
                ctx,
                body,
                &mut 0,
                true,
                Instant::now() + Duration::from_secs(1),
                &|| false,
            )
            .unwrap()
        };
        let missing: Value = serde_json::from_slice(&exchange().unwrap()).unwrap();
        assert_eq!(missing["error"]["code"], "Refused");
        ctx.db()
            .unwrap()
            .execute(
                "ALTER TABLE aws_apigateway_apis RENAME TO unavailable_apis",
                [],
            )
            .unwrap();
        assert_eq!(exchange().unwrap_err().0, "InternalServerErrorException");
    });
}

#[test]
#[expect(
    clippy::disallowed_methods,
    reason = "a single monotonic origin for synthetic completion times"
)]
fn completion_between_polls_observes_the_integration_deadline() {
    let proxy = Proxy::new(Instant::now(), None);
    let mut output = Execution {
        payload: b"ok".to_vec(),
        logs: b"log".to_vec(),
        ..Default::default()
    };
    proxy.finish(proxy.deadline - Duration::from_nanos(1), &mut output);
    assert_eq!(output.stopped, None);
    assert_eq!(output.payload, b"ok");
    proxy.finish(proxy.deadline, &mut output);
    assert_eq!(output.stopped, Some(Termination::Cancelled));
    assert!(output.payload.is_empty());
    assert_eq!(output.logs, b"log");
}
